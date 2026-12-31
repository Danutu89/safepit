package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// The admin API of a real server, with a token made beside it.
func TestAdminCommand(t *testing.T) {
	dir := t.TempDir()
	a, err := app.Start(context.Background(), app.Config{Role: "all", Runtime: "local", Domain: "safepit-cli.test", DataDir: dir, Store: "sqlite",
		AdminListen: "127.0.0.1:0", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	admin := func(args ...string) (string, error) {
		t.Helper()
		out, _, err := runCLI(t, "", func() error { return cmdAdmin(append(args, "--data-dir="+dir)) })
		return out, err
	}
	get := func(url, token, owner string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if owner != "" {
			req.Header.Set(proto.HeaderOwner, owner)
		}
		resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	out, err := admin("create", "--name=ops")
	if err != nil {
		t.Fatal(err)
	}
	token, id := field(t, out, "token"), field(t, out, "id")
	if code, body := get(a.AdminURL+"/admin/v1/nodes", token, ""); code != 200 || !strings.Contains(body, a.Node.ID()) {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := get(a.AdminURL+"/v1/me", token, "dev"); code != 200 || !strings.Contains(body, `"owner_id":"dev"`) {
		t.Fatalf("%d %s", code, body)
	}
	for _, c := range []struct {
		url, token string
		want       int
	}{
		{a.AdminURL + "/admin/v1/nodes", a.APIKey, 401}, {a.AdminURL + "/v1/me", a.APIKey, 401},
		{a.URL + "/admin/v1/nodes", token, 404}, {a.URL + "/v1/me", token, 401}, {a.URL + "/v1/me", a.APIKey, 200},
	} {
		if code, body := get(c.url, c.token, "dev"); code != c.want {
			t.Errorf("%s: %d %s, want %d", c.url, code, body, c.want)
		}
	}

	if out, err = admin("rotate", id); err != nil {
		t.Fatal(err)
	}
	next := field(t, out, "token")
	for _, tok := range []string{token, next} {
		if code, body := get(a.AdminURL+"/admin/v1", tok, ""); code != 200 {
			t.Fatalf("%d %s", code, body)
		}
	}
	if _, err = admin("revoke", id); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{token, next} {
		if code, _ := get(a.AdminURL+"/admin/v1", tok, ""); code != 401 {
			t.Fatalf("a revoked token: %d", code)
		}
	}
	if out, err = admin("ls"); err != nil || !strings.Contains(out, id) || strings.Contains(out, next) {
		t.Fatalf("%s %v", out, err)
	}
	if _, err = admin("rotate", id); err == nil {
		t.Fatal("a revoked token was rotated")
	}
	if _, err = admin("revoke", "none"); err == nil {
		t.Fatal("a token that isn't there was revoked")
	}
	// The files of the server have only its hash.
	db, err := os.ReadFile(filepath.Join(dir, "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	wal, _ := os.ReadFile(filepath.Join(dir, "safepit.db-wal"))
	if s := string(db) + string(wal); strings.Contains(s, token) || strings.Contains(s, next) || !strings.Contains(s, id) {
		t.Fatal("the token itself is in the database")
	}
}

func TestNodeCordonCommand(t *testing.T) {
	dir := t.TempDir()
	a := startOn(t, dir, "sqlite")
	node := func(args ...string) string {
		t.Helper()
		out, _, err := runCLI(t, "", func() error { return cmdNode(append(args, "--data-dir="+dir)) })
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	create := func() int {
		req, _ := http.NewRequest("POST", a.URL+"/v1/sandboxes", nil)
		req.Header.Set("Authorization", "Bearer "+a.APIKey)
		resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	node("cordon", a.Node.ID())
	if out := node("ls"); !strings.Contains(out, "yes") {
		t.Fatal(out)
	}
	if code := create(); code != http.StatusServiceUnavailable {
		t.Fatalf("a create with the only node cordoned: %d", code)
	}
	node("uncordon", a.Node.ID())
	if code := create(); code != http.StatusCreated {
		t.Fatalf("%d", code)
	}
	if _, _, err := runCLI(t, "", func() error { return cmdNode([]string{"cordon", "none", "--data-dir=" + dir}) }); err == nil {
		t.Fatal("a node that isn't there was cordoned")
	}
}

func TestNodeSleepAllCommand(t *testing.T) {
	dir := t.TempDir()
	a, err := app.Start(t.Context(), app.Config{Role: "all", Runtime: "local", Domain: "safepit-cli.test", DataDir: dir, Store: "sqlite",
		HibernateAfter: time.Hour, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	node := func(args ...string) (string, error) {
		out, _, err := runCLI(t, "", func() error { return cmdNode(append(args, "--data-dir="+dir)) })
		return out, err
	}
	out, err := node("sleep-all", a.Node.ID(), "--timeout=1m")
	if err != nil || !strings.Contains(out, "reboot its machine now") {
		t.Fatalf("%s %v", out, err)
	}
	if out, err := node("ls"); err != nil || !strings.Contains(out, " asleep") || !strings.Contains(out, "VERSION") {
		t.Errorf("%s %v", out, err)
	}
	if out, err := node("sleep-all", a.Node.ID(), "--cancel"); err != nil || !strings.Contains(out, "may wake again") {
		t.Errorf("%s %v", out, err)
	}
	if out, err := node("ls"); err != nil || strings.Contains(out, " asleep") {
		t.Errorf("%s %v", out, err)
	}
	for _, bad := range [][]string{{"sleep-all"}, {"sleep-all", "none"}, {"sleep-all", a.Node.ID(), "--timeout=0s"}} {
		if out, err := node(bad...); err == nil {
			t.Errorf("%v: %s", bad, out)
		}
	}
}

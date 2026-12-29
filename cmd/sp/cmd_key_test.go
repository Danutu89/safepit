package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/store"
)

// startOn starts a gateway + node on dir, stopped at the end of the test.
func startOn(t *testing.T, dir, dsn string) *app.App {
	t.Helper()
	a, err := app.Start(context.Background(), app.Config{
		Role: "all", Runtime: "local", Domain: "safepit-cli.test", DataDir: dir, Store: dsn,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func key(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runCLI(t, "", func() error { return cmdKey(args) })
}

func field(t *testing.T, out, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + name + `: (.*)$`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no %q in the output", name)
	}
	return m[1]
}

func listWith(t *testing.T, a *app.App, apiKey string) int {
	t.Helper()
	req, _ := http.NewRequest("GET", a.URL+"/v1/sandboxes", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// Keys are made, listed and revoked on the store of a running server.
func TestKeyCommand(t *testing.T) {
	dir := t.TempDir()
	a := startOn(t, dir, "sqlite")
	out, _, err := key(t, "create", "--data-dir="+dir, "--owner=alice", "--name=ci")
	if err != nil {
		t.Fatal(err)
	}
	plain, id := field(t, out, "key"), field(t, out, "id")
	if !strings.HasPrefix(plain, "sp_") || field(t, out, "owner") != "alice" || field(t, out, "name") != "ci" {
		t.Fatalf("create: owner %q name %q", field(t, out, "owner"), field(t, out, "name"))
	}
	if code := listWith(t, a, plain); code != http.StatusOK {
		t.Fatalf("new key: %d", code)
	}

	out, stderr, err := key(t, "ls", "--data-dir="+dir)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(id + ` +alice +ci +` + plain[:12] + `… +\S+Z Go-http-client +\S+Z +- +- +none\n`).MatchString(out) {
		t.Errorf("ls does not list the new key")
	}
	for _, secret := range []string{plain, store.HashKey(plain), a.APIKey, store.HashKey(a.APIKey)} {
		if strings.Contains(out+stderr, secret) {
			t.Error("ls shows a key or its hash")
		}
	}

	out, stderr, err = key(t, "revoke", id, "--data-dir="+dir)
	if err != nil || out != "revoked API key "+id+"\n" || stderr != "" {
		t.Fatalf("revoke: %q %q %v", out, stderr, err)
	}
	if code := listWith(t, a, plain); code != http.StatusUnauthorized {
		t.Errorf("revoked key: %d, want 401", code)
	}
	if code := listWith(t, a, a.APIKey); code != http.StatusOK {
		t.Errorf("the other key: %d", code)
	}

	// The last active one: allowed, with a warning.
	k, err := a.Store.LookupAPIKey(context.Background(), store.HashKey(a.APIKey))
	if err != nil {
		t.Fatal(err)
	}
	_, stderr, err = key(t, "revoke", "--data-dir="+dir, k.ID)
	if err != nil || !strings.Contains(stderr, "no active API key") || !strings.Contains(stderr, "sp key create") {
		t.Errorf("revoke the last key: %q %v", stderr, err)
	}
	out, _, err = key(t, "ls", "--data-dir="+dir)
	if err != nil || strings.Count(out, "\n") != 3 || len(regexp.MustCompile(`(?m) \d\S+Z +\d\S+Z +- +none$`).FindAllString(out, -1)) != 2 {
		t.Errorf("ls after revoking both: %v\n%s", err, out)
	}
}

func TestKeyCommandErrors(t *testing.T) {
	dir := t.TempDir()
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no command":      {nil, "usage: sp key create"},
		"unknown command": {[]string{"add"}, `unknown key command "add"`},
		"empty owner":     {[]string{"create", "--data-dir=" + dir, "--owner="}, "--owner"},
		"no id":           {[]string{"revoke", "--data-dir=" + dir}, "usage: sp key revoke"},
		"unknown id":      {[]string{"revoke", "key_nope", "--data-dir=" + dir}, `no API key "key_nope"`},
		"memory store":    {[]string{"ls", "--store=memory"}, "only exists inside the server"},
		"stray argument":  {[]string{"create", "alice", "--data-dir=" + dir}, `unexpected argument "alice"`},
	} {
		if _, _, err := key(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// A key made before the server imported state.json would make the server skip
// the import: sandboxes and keys of the old store would be gone.
func TestKeyCreateWaitsForStateImport(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "state.json")
	m, err := store.OpenFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	const old = "sp_old"
	if err := m.CreateAPIKey(context.Background(), store.APIKey{ID: "k1", OwnerID: "o1", Hash: store.HashKey(old)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := key(t, "create", "--data-dir="+dir); err == nil || !strings.Contains(err.Error(), legacy) {
		t.Fatalf("create next to a state.json that waits for its import: %v", err)
	}
	a := startOn(t, dir, "sqlite")
	if code := listWith(t, a, old); code != http.StatusOK {
		t.Fatalf("imported key: %d", code)
	}
	if _, _, err := key(t, "create", "--data-dir="+dir); err != nil {
		t.Fatalf("create after the import: %v", err)
	}
}

// The file store is read only at start: a running server neither sees the
// change nor keeps it.
func TestKeyCommandWarnsAboutFileStore(t *testing.T) {
	dir := t.TempDir()
	out, stderr, err := key(t, "create", "--data-dir="+dir, "--store=file")
	if err != nil || !strings.Contains(stderr, "stop the server") {
		t.Fatalf("create: %q %v", stderr, err)
	}
	if a := startOn(t, dir, "file"); a.APIKey != "" || listWith(t, a, field(t, out, "key")) != http.StatusOK {
		t.Fatal("the server does not use the key made before it started")
	}
}

// The server says once what the key is, then how to make another.
func TestServerPrintsHowToMakeAKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	start := func() (*app.App, string) {
		a := startOn(t, dir, "sqlite")
		var out bytes.Buffer
		printServerInfo(&out, a, keyCreateCommand(dir, "sqlite:"+filepath.Join(dir, "safepit.db")))
		a.Close()
		return a, out.String()
	}
	hint := "sp key create --data-dir='" + dir + "'\n"
	a, out := start()
	if !strings.Contains(out, "API key:   "+a.APIKey+"\n") || strings.Contains(out, "sp key create") {
		t.Error("the first start does not print the key")
	}
	if _, out = start(); !strings.Contains(out, "API key:   already in the store") || !strings.Contains(out, hint) {
		t.Errorf("second start does not say how to make another key")
	}
	keys, err := store.OpenSQLite(filepath.Join(dir, "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := keys.ListAPIKeys(context.Background())
	keys.Close()
	if err != nil || len(list) != 1 {
		t.Fatalf("%d keys after two starts, %v", len(list), err)
	}
	if _, _, err := key(t, "revoke", list[0].ID, "--data-dir="+dir); err != nil {
		t.Fatal(err)
	}
	if a, out = start(); a.APIKey != "" || !strings.Contains(out, "API key:   none active") || !strings.Contains(out, hint) {
		t.Errorf("start after the last key was revoked does not say so")
	}
}

func TestKeyCreateCommandHidesTheDSN(t *testing.T) {
	for dsn, want := range map[string]string{
		"sqlite:/var/lib/safepit/safepit.db":     "sp key create --data-dir=/var/lib/safepit",
		"sqlite":                                 "sp key create --data-dir=/var/lib/safepit",
		"sqlite:/srv/other.db":                   "sp key create --data-dir=/var/lib/safepit --store=sqlite:/srv/other.db",
		"file":                                   "sp key create --data-dir=/var/lib/safepit --store=file",
		"postgres":                               "sp key create --data-dir=/var/lib/safepit --store=postgres",
		"postgresql://u:hunter2@db:5432/safepit": "sp key create --data-dir=/var/lib/safepit --store=postgres",
		"postgres://u:hunter2@db/safepit?a=b&c=d": "sp key create --data-dir=/var/lib/safepit --store=postgres",
	} {
		if got := keyCreateCommand("/var/lib/safepit", dsn); got != want {
			t.Errorf("%s: %q, want %q", dsn, got, want)
		}
	}
}

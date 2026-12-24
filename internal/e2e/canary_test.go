package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// syncBuffer is a log that is read while the server still writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The value of a secret is looked for everywhere a sandbox, a caller of the API
// or a reader of the host's disk could find it, while the sandbox attacks.
func TestSecretCanary(t *testing.T) {
	const canary = "canary-5f1c-value-of-the-secret"
	ctx := context.Background()

	var mu sync.Mutex
	var used int
	var leaked []string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if strings.Contains(fmt.Sprint(r.Header, r.URL), canary) {
			mu.Lock()
			leaked = append(leaked, r.URL.Path)
			mu.Unlock()
		}
	}))
	defer other.Close()
	_, port, _ := net.SplitHostPort(other.Listener.Addr().String())
	elsewhere := "http://localhost:" + port
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") == canary {
			mu.Lock()
			used++
			mu.Unlock()
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, elsewhere+"/redirected", http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("X-Echo", r.Header.Get("X-Key"))
		fmt.Fprintf(w, "you sent %v", r.Header)
	}))
	defer site.Close()

	dir := t.TempDir()
	logs := &syncBuffer{}
	a, c := start(t, app.Config{
		DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db"),
		Logger:      slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		IdleTimeout: 300 * time.Millisecond, HibernateAfter: 100 * time.Millisecond, TickInterval: 25 * time.Millisecond,
	})
	owner, err := a.Store.LookupAPIKey(ctx, store.HashKey(c.key))
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := os.ReadFile(filepath.Join(dir, "cluster-secret"))
	if err != nil {
		t.Fatal(err)
	}
	sec, err := gateway.SealSecret(strings.TrimSpace(string(cluster)), owner.OwnerID, "site", gateway.SecretConfig{
		Bindings: []gateway.Binding{{Domain: "127.0.0.1", Header: "X-Key"}},
		Env:      []string{"SITE_KEY"},
	}, canary)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.PutSecret(ctx, sec); err != nil {
		t.Fatal(err)
	}

	clean := func(where, s string) {
		t.Helper()
		if strings.Contains(s, canary) {
			t.Errorf("%s has the value", where)
		}
	}
	call := func(want int, method, path string, in any) string {
		t.Helper()
		code, body := c.doBody(method, path, in)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, body)
		}
		clean(method+" "+path, string(body))
		return string(body)
	}
	// The sites of the test have no certificate, so the request allows http.
	egress := map[string]any{
		"allow_domains": []string{"127.0.0.1", "localhost"}, "block_private": false,
		"credentials": []any{map[string]any{"secret": "site", "allow_http": true}},
	}
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", map[string]any{"egress": egress}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	path := "/v1/sandboxes/" + sb.ID
	call(http.StatusBadRequest, "POST", "/v1/sandboxes", map[string]any{"egress": egress, "env": map[string]string{"SITE_KEY": "x"}})

	shell := func(id, script string) string {
		t.Helper()
		res, err := c.sandbox(id).Exec(ctx, proto.ExecRequest{Shell: script})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("%s: %+v %v", script, res, err)
		}
		return res.Stdout
	}
	inside := func(id string) {
		t.Helper()
		if got := shell(id, `printf %s "$SITE_KEY"`); got != gateway.DefaultPlaceholder {
			t.Errorf("SITE_KEY in %s = %q", id, got)
		}
		clean("the environment", shell(id, "env"))
		clean("a file", shell(id, "cat dump answers"))
	}

	// What the sandbox gets back, whatever it asks for, goes in its own files.
	proxy, err := url.Parse(shell(sb.ID, `env > dump; printf %s "$HTTP_PROXY"`))
	if err != nil || proxy.Host == "" {
		t.Fatalf("HTTP_PROXY = %v %v", proxy, err)
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true}, Timeout: 10 * time.Second}
	var answers strings.Builder
	for _, tc := range []struct{ url, host string }{
		{site.URL + "/echo", ""},
		{site.URL + "/fake-host", "localhost:" + port},
		{site.URL + "/redirect", ""},
		{elsewhere + "/direct", ""},
		{elsewhere + "/fake-host", "127.0.0.1"},
		{"http://not-allowed.test/", "127.0.0.1"},
	} {
		req, _ := http.NewRequest("GET", tc.url, nil)
		req.Host = tc.host
		req.Header.Set("X-Key", gateway.DefaultPlaceholder)
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		fmt.Fprintln(&answers, tc.url, resp.Status, resp.Header, string(b))
	}
	clean("an answer of the proxy", answers.String())
	mu.Lock()
	if used == 0 {
		t.Error("the site never got the value")
	}
	if len(leaked) != 0 {
		t.Errorf("another host got the value: %v", leaked)
	}
	mu.Unlock()
	if err := c.sandbox(sb.ID).WriteFile(ctx, "/answers", []byte(answers.String())); err != nil {
		t.Fatal(err)
	}
	inside(sb.ID)

	call(http.StatusOK, "GET", "/v1/sandboxes", nil)
	call(http.StatusOK, "GET", path, nil)
	call(http.StatusOK, "GET", path+"/egress", nil)
	call(http.StatusOK, "PATCH", path+"/egress", map[string]any{"credentials": egress["credentials"]})
	if got := call(http.StatusOK, "GET", "/v1/secrets", nil); !strings.Contains(got, "SITE_KEY") {
		t.Errorf("GET /v1/secrets = %s", got)
	}

	// A fork and a hibernated sandbox, whose snapshot is on the disk, have
	// only the placeholder too.
	var child proto.Sandbox
	if code := c.do("POST", path+"/fork", map[string]any{}, &child); code != http.StatusCreated {
		t.Fatalf("fork: %d", code)
	}
	inside(child.ID)
	waitState(t, c, sb.ID, proto.StateHibernated, 10*time.Second)
	waitState(t, c, child.ID, proto.StateHibernated, 10*time.Second)
	placeholders := 0
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil // the server is running: files come and go
		}
		if b, err := os.ReadFile(p); err == nil {
			clean(strings.TrimPrefix(p, dir), string(b))
			if bytes.Contains(b, []byte("SITE_KEY="+gateway.DefaultPlaceholder)) {
				placeholders++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if placeholders == 0 {
		t.Error("the search didn't see the files of the sandbox")
	}
	inside(sb.ID)

	log := logs.String()
	clean("the log", log)
	if !strings.Contains(log, sb.ID) {
		t.Error("the search didn't see the log")
	}
}

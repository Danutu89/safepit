package guest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func newHookGuest(t *testing.T, cfg Config) (*Server, *Client, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	if cfg.Root == "" {
		cfg.Root = t.TempDir()
	}
	if cfg.StateDir == "" {
		cfg.StateDir = t.TempDir()
	}
	if cfg.BaseEnv == nil {
		cfg.BaseEnv = []string{"PATH=/usr/bin:/bin", "BASE_ONLY=base-value"}
	}
	cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.ControlHandler())
	t.Cleanup(func() {
		s.Close()
		ts.Close()
	})
	return s, &Client{Base: ts.URL, HTTP: ts.Client()}, logs
}

func writeHook(t *testing.T, dir, name, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func waitHook(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitFileContains(t *testing.T, path, want string) {
	t.Helper()
	waitHook(t, filepath.Base(path)+" to contain "+want, func() bool {
		b, err := os.ReadFile(path)
		return err == nil && strings.Contains(string(b), want)
	})
}

func TestStartHooksRunInOrderWithMergedEnvOncePerIdentity(t *testing.T) {
	root := t.TempDir()
	hooks := filepath.Join(root, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	writeHook(t, hooks, "20-second", `echo "second" >> "`+out+`"`+"\n", 0o755)
	writeHook(t, hooks, "10-first", `echo "first:$HTTP_PROXY:$FOO:$NAVI_PAIR_CODE:$SAFEPIT_SANDBOX_ID:$BASE_ONLY" >> "`+out+`"`+"\n", 0o755)
	writeHook(t, hooks, "05-plain", `echo "not-executable" >> "`+out+`"`+"\n", 0o644)
	writeHook(t, hooks, "30-not-exec", `echo "also-not-executable" >> "`+out+`"`+"\n", 0o600)
	if err := os.Mkdir(filepath.Join(hooks, "40-dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	_, c, logs := newHookGuest(t, Config{
		Root:          root,
		StartHooksDir: hooks,
		Env:           map[string]string{"HTTP_PROXY": "http://127.0.0.1:3128"},
	})
	const secret = "TOP-SECRET-PAIR-CODE-123"
	const unique = "VALUE-UNIQUE-987"
	if err := c.SetEnv(context.Background(), map[string]string{
		"SAFEPIT_SANDBOX_ID": "sb-one",
		"FOO":                unique,
		"NAVI_PAIR_CODE":     secret,
	}); err != nil {
		t.Fatal(err)
	}
	waitFileContains(t, out, "second\n")
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	want := "first:http://127.0.0.1:3128:" + unique + ":" + secret + ":sb-one:base-value\nsecond\n"
	if string(b) != want {
		t.Fatalf("hook output:\n%s\nwant:\n%s", b, want)
	}
	logText := logs.String()
	if !strings.Contains(logText, "hook=10-first") || !strings.Contains(logText, "hook=20-second") {
		t.Errorf("hooks were not logged: %s", logText)
	}
	if strings.Contains(logText, secret) || strings.Contains(logText, unique) {
		t.Errorf("the log carries an environment value: %s", logText)
	}

	// Later SetEnv calls for the same sandbox do not run the hooks again.
	if err := c.SetEnv(context.Background(), map[string]string{"FOO": "changed", "SAFEPIT_SANDBOX_ID": "sb-one"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	b, err = os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != want {
		t.Fatalf("hooks ran again for the same sandbox ID:\n%s", b)
	}

	// A restored or forked VM gets the hooks once more for its new ID, with
	// the newly merged environment.
	if err := c.SetEnv(context.Background(), map[string]string{
		"SAFEPIT_SANDBOX_ID": "sb-fork",
		"NAVI_PAIR_CODE":     "NEW-PAIR-CODE",
	}); err != nil {
		t.Fatal(err)
	}
	waitHook(t, "the fork hook run", func() bool {
		b, err := os.ReadFile(out)
		if err != nil {
			return false
		}
		return strings.Count(string(b), "second\n") == 2
	})
	b, _ = os.ReadFile(out)
	wantFork := "first:http://127.0.0.1:3128:changed:NEW-PAIR-CODE:sb-fork:base-value\nsecond\n"
	if !strings.HasSuffix(string(b), wantFork) {
		t.Fatalf("after a new sandbox ID:\n%s\nwant suffix:\n%s", b, wantFork)
	}
	if strings.Contains(logs.String(), "TOP-SECRET-PAIR-CODE-123") || strings.Contains(logs.String(), "NEW-PAIR-CODE") || strings.Contains(logs.String(), unique) {
		t.Errorf("the log carries an environment value: %s", logs.String())
	}
}

func TestStartHooksMissingDirectoryIsNoOp(t *testing.T) {
	_, c, _ := newHookGuest(t, Config{StartHooksDir: filepath.Join(t.TempDir(), "missing")})
	if err := c.SetEnv(context.Background(), map[string]string{"SAFEPIT_SANDBOX_ID": "sb-one", "FOO": "bar"}); err != nil {
		t.Fatal(err)
	}
	res, err := c.Exec(context.Background(), proto.ExecRequest{Shell: "echo ok"})
	if err != nil || res.Stdout != "ok\n" || res.ExitCode != 0 {
		t.Fatalf("after a missing hooks dir: %+v %v", res, err)
	}
}

func TestStartHooksFailingHookDoesNotStopTheNextOrTheServer(t *testing.T) {
	root := t.TempDir()
	hooks := filepath.Join(root, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "after")
	writeHook(t, hooks, "10-fail", "echo boom >&2\nexit 7\n", 0o755)
	writeHook(t, hooks, "20-after", `echo ran > "`+out+`"`+"\n", 0o755)
	_, c, logs := newHookGuest(t, Config{Root: root, StartHooksDir: hooks})
	if err := c.SetEnv(context.Background(), map[string]string{"SAFEPIT_SANDBOX_ID": "sb-one"}); err != nil {
		t.Fatal(err)
	}
	waitFileContains(t, out, "ran")
	waitHook(t, "the failed hook to be logged", func() bool {
		return strings.Contains(logs.String(), "start hook failed") && strings.Contains(logs.String(), "hook=10-fail")
	})
	res, err := c.Exec(context.Background(), proto.ExecRequest{Shell: "echo still-up"})
	if err != nil || res.Stdout != "still-up\n" {
		t.Fatalf("server after a failed hook: %+v %v", res, err)
	}
	if strings.Contains(logs.String(), "boom") {
		t.Errorf("hook stderr leaked into the log: %s", logs.String())
	}
}

func TestStartHooksDefaultDirUnderRoot(t *testing.T) {
	root := t.TempDir()
	hooks := filepath.Join(root, "etc", "safepit", "start.d")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "ran")
	writeHook(t, hooks, "10-default", `echo yes > "`+out+`"`+"\n", 0o755)
	s, c, _ := newHookGuest(t, Config{Root: root})
	if want := filepath.Join(root, "etc", "safepit", "start.d"); s.cfg.StartHooksDir != want {
		t.Fatalf("default hooks dir %q, want %q", s.cfg.StartHooksDir, want)
	}
	if err := c.SetEnv(context.Background(), map[string]string{"SAFEPIT_SANDBOX_ID": "sb-default"}); err != nil {
		t.Fatal(err)
	}
	waitFileContains(t, out, "yes")
}

// A template-snapshot VM stays locked and runs no hooks; a sandbox made from
// its snapshot runs them once it receives its identity (POST /v1/identity).
func TestStartHooksWaitForIdentityOnALockedTemplateVM(t *testing.T) {
	root := t.TempDir()
	hooks := filepath.Join(root, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "env")
	writeHook(t, hooks, "10-navi", `echo "$SAFEPIT_SANDBOX_ID:$HTTP_PROXY:$EXTRA" > "`+out+`"`+"\n", 0o755)
	s, err := New(Config{
		Root: root, StateDir: t.TempDir(), StartHooksDir: hooks, Locked: true,
		Env:    map[string]string{"HTTP_PROXY": "http://127.0.0.1:3128"},
		Logger: slog.New(slog.NewTextHandler(&syncBuffer{}, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.ControlHandler())
	t.Cleanup(func() { s.Close(); ts.Close() })
	c := &Client{Base: ts.URL, HTTP: ts.Client()}
	ctx := context.Background()
	if err := c.PrepareTemplate(ctx); err != nil {
		t.Fatal(err)
	}
	var se *StatusError
	if err := c.SetEnv(ctx, map[string]string{"EXTRA": "x"}); !errors.As(err, &se) || se.Code != http.StatusServiceUnavailable {
		t.Fatalf("SetEnv on a locked template: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a hook ran during template boot: %v", err)
	}
	if s.hooksRan {
		t.Fatal("hooks marked as run during template boot")
	}
	req := proto.IdentityRequest{
		Hostname: "sb-copy", UnixNano: time.Now().UnixNano(), Entropy: bytes.Repeat([]byte{9}, 32),
		Env: map[string]string{"SAFEPIT_SANDBOX_ID": "sb-copy", "EXTRA": "id-env"},
	}
	if err := c.Identify(ctx, req); err != nil {
		t.Fatal(err)
	}
	waitFileContains(t, out, "sb-copy:http://127.0.0.1:3128:id-env")
}

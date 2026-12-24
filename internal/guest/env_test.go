package guest

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestSetEnv(t *testing.T) {
	_, c := newTestGuest(t)
	ctx := context.Background()

	// Initial Config.Env is visible.
	res, err := c.Exec(ctx, proto.ExecRequest{Shell: `printf '%s|%s' "$SAFEPIT_TEST" "$ADDED"`})
	if err != nil || res.Stdout != "1|" {
		t.Fatalf("initial env: %q %v", res.Stdout, err)
	}
	// PUT /v1/env merges and overwrites existing keys for later commands.
	if err := c.SetEnv(ctx, map[string]string{"ADDED": "yes", "SAFEPIT_TEST": "2"}); err != nil {
		t.Fatal(err)
	}
	res, err = c.Exec(ctx, proto.ExecRequest{Shell: `printf '%s|%s' "$SAFEPIT_TEST" "$ADDED"`})
	if err != nil || res.Stdout != "2|yes" {
		t.Fatalf("after SetEnv: %q %v", res.Stdout, err)
	}
	// Per-request env still wins over the merged agent env.
	res, err = c.Exec(ctx, proto.ExecRequest{Shell: `printf %s "$ADDED"`, Env: map[string]string{"ADDED": "req"}})
	if err != nil || res.Stdout != "req" {
		t.Fatalf("request env override: %q %v", res.Stdout, err)
	}

	// Invalid keys are rejected with 400.
	for _, key := range []string{"", "A=B", "A\x00B"} {
		err := c.SetEnv(ctx, map[string]string{key: "v"})
		var se *StatusError
		if !errors.As(err, &se) || se.Code != http.StatusBadRequest {
			t.Fatalf("key %q: want 400, got %v", key, err)
		}
	}
	// Malformed JSON is rejected too.
	req, _ := http.NewRequest(http.MethodPut, c.Base+"/v1/env", strings.NewReader("{"))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad json: want 400, got %d", resp.StatusCode)
	}
}

// A virtualenv put first in the sandbox's PATH decides which command runs, as
// it does through a shell.
func TestExecFindsTheCommandInItsOwnPath(t *testing.T) {
	_, c := newTestGuest(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ls"), []byte("#!/bin/sh\necho mine\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := dir + ":/usr/bin:/bin"
	for name, want := range map[string]string{"ls": "mine\n", "basename": ""} {
		res, err := c.Exec(t.Context(), proto.ExecRequest{Cmd: []string{name}, Env: map[string]string{"PATH": path}})
		if err != nil || res.Stdout != want {
			t.Errorf("%s: %+v %v", name, res, err)
		}
	}
	res, err := c.Exec(t.Context(), proto.ExecRequest{Cmd: []string{"basename", "a/b"}, Env: map[string]string{"PATH": dir}})
	if err == nil && res.ExitCode == 0 {
		t.Errorf("a command outside the given PATH ran: %+v", res)
	}
}

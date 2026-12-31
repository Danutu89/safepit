package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestSetCommand(t *testing.T) {
	setupTestHome(t)
	var got string
	var sb proto.Sandbox
	old := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + strings.TrimSpace(string(b))
		if old {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"unknown field \"name\"; valid fields: disk_mib, memory_mib, restart, vcpus"}`)
			return
		}
		_ = writeJSON(w, sb)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")

	tomorrow := time.Now().Add(24 * time.Hour)
	for _, c := range []struct {
		args       []string
		sb         proto.Sandbox
		sent, says string
	}{
		{[]string{"sb1", "--name", "Login page", "--timeout", "24h"}, proto.Sandbox{ID: "sb1", Name: "Login page", ExpiresAt: &tomorrow},
			`{"name":"Login page","timeout_sec":86400}`, "sb1 is \"Login page\" and is deleted in 24h\n"},
		{[]string{"--timeout", "never", "sb1"}, proto.Sandbox{ID: "sb1"}, `{"timeout_sec":0}`, "sb1 has no name and is not deleted by itself\n"},
		{[]string{"sb1", "--idle-pause", "30m"}, proto.Sandbox{ID: "sb1", IdleLimits: proto.IdleLimits{IdlePauseSec: 1800}}, `{"idle_pause_sec":1800}`, "sb1 has no name and is not deleted by itself; it is paused after 30m without a call\n"},
		{[]string{"sb1", "--idle-pause", "never"}, proto.Sandbox{ID: "sb1", IdleLimits: proto.IdleLimits{IdlePauseSec: -1}}, `{"idle_pause_sec":-1}`, "sb1 has no name and is not deleted by itself; it is not paused for being idle\n"},
		{[]string{"sb1", "--idle-pause", "default"}, proto.Sandbox{ID: "sb1"}, `{"idle_pause_sec":0}`, "sb1 has no name and is not deleted by itself; it is paused as its server does\n"},
		{[]string{"sb1", "--name="}, proto.Sandbox{ID: "sb1"}, `{"name":""}`, "sb1 has no name and is not deleted by itself\n"},
	} {
		sb = c.sb
		_, errOut := captureCLI(t, nil)
		if err := cmdSet(c.args); err != nil {
			t.Fatal(err)
		}
		if want := "PATCH /v1/sandboxes/sb1 " + c.sent; got != want {
			t.Errorf("%q: the server got %s, want %s", c.args, got, want)
		}
		if errOut.String() != c.says {
			t.Errorf("%q: printed %q, want %q", c.args, errOut, c.says)
		}
	}

	got = ""
	for _, args := range [][]string{{"sb1"}, {"--name", "x"}, {"sb1", "--timeout", "0"}, {"sb1", "--timeout", "-1h"}, {"sb1", "--timeout", "tomorrow"}, {"sb1", "--idle-pause", "0"}} {
		if err := cmdSet(args); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
	if got != "" {
		t.Errorf("a wrong command asked the server %s", got)
	}

	old = true
	if err := cmdSet([]string{"sb1", "--name", "x"}); err == nil || !strings.Contains(err.Error(), "older than this sp") {
		t.Errorf("an old server: %v", err)
	}
}

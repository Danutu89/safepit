package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestPauseAndResume(t *testing.T) {
	setupTestHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/sandboxes/sb1/pause":
			json.NewEncoder(w).Encode(proto.Sandbox{ID: "sb1", State: proto.StatePaused, PauseReason: proto.PausedByUser})
		case "POST /v1/sandboxes/sb1/resume":
			json.NewEncoder(w).Encode(proto.Sandbox{ID: "sb1", State: proto.StateRunning})
		default:
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(proto.Error{Error: "sandbox not found"})
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")

	for want, cmd := range map[string]func([]string) error{"paused\n": cmdPause, "running\n": cmdResume} {
		out, _ := captureCLI(t, nil)
		if err := cmd([]string{"sb1"}); err != nil || out.String() != want {
			t.Errorf("printed %q (%v), want %q", out, err, want)
		}
		if err := cmd([]string{"sb2"}); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("another sandbox: %v", err)
		}
		if err := cmd(nil); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("no id: %v", err)
		}
	}
}

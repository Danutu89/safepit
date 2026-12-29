package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestCreateThatWaits(t *testing.T) {
	setupTestHome(t)
	var got proto.CreateSandboxRequest
	asked := 0
	answer := `{"id":"sb1","state":"queued","queue":{"position":2,"expires_at":"2026-01-02T03:04:05Z"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		got = proto.CreateSandboxRequest{}
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(answer))
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_API_KEY", "k")
	create := func(args ...string) (string, string, error) {
		return runCLI(t, "", func() error { return cmdCreate(append([]string{"--url", srv.URL}, args...)) })
	}
	out, stderr, err := create("--queue", "1h")
	if err != nil || got.QueueSec != 3600 || out != "sb1\n" || !strings.Contains(stderr, "number 2 in the queue") || !strings.Contains(stderr, "sp rm sb1") {
		t.Errorf("%q %q %v, asked for %+v", out, stderr, err, got)
	}
	answer = `{"id":"sb1","state":"running"}` // there was a place
	if out, stderr, err := create("--queue", "24h"); err != nil || got.QueueSec != 86400 || out != "sb1\n" || stderr != "" {
		t.Errorf("%q %q %v", out, stderr, err)
	}
	asked = 0
	for _, args := range [][]string{{"--queue", "59s"}, {"--queue", "25h"}, {"--queue", "-1h"}, {"--queue", "1h", "--setup-file", varsFile(t, "true")}} {
		if _, _, err := create(args...); err == nil || !strings.Contains(err.Error(), "--queue") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if _, _, err := runCLI(t, "", func() error { return cmdCode([]string{"--url", srv.URL, "--queue", "1h"}) }); err == nil || !strings.Contains(err.Error(), "--queue") {
		t.Errorf("sp code: %v", err)
	}
	if asked != 0 {
		t.Errorf("the server was asked %d times", asked)
	}
}

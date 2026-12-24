package guest

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func newLockedGuest(t *testing.T) (*Server, *Client) {
	t.Helper()
	s, err := New(Config{Root: t.TempDir(), StateDir: t.TempDir(), Locked: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.ControlHandler())
	t.Cleanup(func() {
		ts.Close()
		s.Close()
	})
	return s, &Client{Base: ts.URL, HTTP: ts.Client()}
}

func testIdentity() proto.IdentityRequest {
	return proto.IdentityRequest{
		Hostname: "sb-one", UnixNano: time.Now().UnixNano(), Entropy: bytes.Repeat([]byte{7}, 32),
		Env: map[string]string{"SAFEPIT_SANDBOX_ID": "sb-one"},
	}
}

func wantStatus(t *testing.T, err error, code int) {
	t.Helper()
	var se *StatusError
	if !errors.As(err, &se) || se.Code != code {
		t.Fatalf("got %v, want status %d", err, code)
	}
}

func TestLockedAgentRefusesEverythingBeforeItsIdentity(t *testing.T) {
	s, c := newLockedGuest(t)
	h := s.ControlHandler()
	for _, r := range []struct{ method, path string }{
		{"GET", "/v1/status"}, {"POST", "/v1/system/sync"}, {"PUT", "/v1/env"}, {"PUT", "/v1/ca"},
		{"POST", "/v1/exec"}, {"GET", "/v1/files?path=/etc/passwd"}, {"PUT", "/v1/files?path=/x"},
		{"GET", "/v1/procs"}, {"POST", "/v1/procs"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(r.method, r.path, strings.NewReader("{}")))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s answered %d before the identity", r.method, r.path, w.Code)
		}
	}
	w := httptest.NewRecorder()
	s.PreviewHandler().ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("a preview answered %d before the identity", w.Code)
	}

	ctx := context.Background()
	if err := c.PrepareTemplate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Identify(ctx, testIdentity()); err != nil {
		t.Fatal(err)
	}
	res, err := c.Exec(ctx, proto.ExecRequest{Shell: "echo $SAFEPIT_SANDBOX_ID"})
	if err != nil || strings.TrimSpace(res.Stdout) != "sb-one" {
		t.Fatalf("exec after the identity: %+v, %v", res, err)
	}
	wantStatus(t, c.PrepareTemplate(ctx), http.StatusConflict)
}

func TestIdentityWorksOnce(t *testing.T) {
	_, c := newLockedGuest(t)
	ctx := context.Background()
	if err := c.Identify(ctx, testIdentity()); err != nil {
		t.Fatal(err)
	}
	again := testIdentity()
	again.Env["SAFEPIT_SANDBOX_ID"] = "sb-two"
	wantStatus(t, c.Identify(ctx, again), http.StatusConflict)
	res, err := c.Exec(ctx, proto.ExecRequest{Shell: "echo $SAFEPIT_SANDBOX_ID"})
	if err != nil || strings.TrimSpace(res.Stdout) != "sb-one" {
		t.Fatalf("a second identity changed the first: %+v, %v", res, err)
	}

	_, plain := newTestGuest(t)
	wantStatus(t, plain.Identify(ctx, testIdentity()), http.StatusConflict)
	wantStatus(t, plain.PrepareTemplate(ctx), http.StatusConflict)
}

func TestIdentityIsCheckedWhole(t *testing.T) {
	s, c := newLockedGuest(t)
	ctx := context.Background()
	for name, change := range map[string]func(*proto.IdentityRequest){
		"no hostname":     func(r *proto.IdentityRequest) { r.Hostname = "" },
		"hosts injection": func(r *proto.IdentityRequest) { r.Hostname = "a\n10.0.0.1 b" },
		"no clock":        func(r *proto.IdentityRequest) { r.UnixNano = 0 },
		"no entropy":      func(r *proto.IdentityRequest) { r.Entropy = nil },
		"little entropy":  func(r *proto.IdentityRequest) { r.Entropy = make([]byte, 31) },
		"bad env":         func(r *proto.IdentityRequest) { r.Env = map[string]string{"A=B": "c"} },
	} {
		req := testIdentity()
		change(&req)
		err := c.Identify(ctx, req)
		var se *StatusError
		if !errors.As(err, &se) || se.Code != http.StatusBadRequest {
			t.Errorf("%s: %v, want 400", name, err)
		}
		if !s.locked.Load() {
			t.Fatalf("%s: a refused identity unlocked the agent", name)
		}
	}

	// A failure half way leaves it locked for good.
	req := testIdentity()
	req.CA = []byte("not a certificate")
	wantStatus(t, c.Identify(ctx, req), http.StatusBadRequest)
	if !s.locked.Load() {
		t.Fatal("a failed identity unlocked the agent")
	}
	wantStatus(t, c.Identify(ctx, testIdentity()), http.StatusConflict)
}

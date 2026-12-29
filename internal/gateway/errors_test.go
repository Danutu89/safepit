package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *testServer) callWith(owner, method, path, body string, header map[string]string) *httptest.ResponseRecorder {
	s.t.Helper()
	req := httptest.NewRequest(method, "http://api.test.local"+path, strings.NewReader(body)).WithContext(s.t.Context())
	req.Header.Set("Authorization", "Bearer "+s.keys[owner])
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// Every error says what it is and whether to try again, in both forms, whether
// the gateway made it, the node or the guest.
func TestErrorsHaveACode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), func(c *Config) { c.MaxSandboxesPerOwner = 2 })
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/guest/v1/files"):
			writeJSON(w, http.StatusNotFound, proto.Error{Error: "no such file"})
		case strings.HasSuffix(r.URL.Path, "/guest/v1/status"):
			http.Error(w, "plain", http.StatusBadGateway)
		case strings.HasSuffix(r.URL.Path, "/guest/v1/procs"):
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": strings.Repeat("x", maxProxiedError)})
		case strings.Contains(r.URL.Path, "/guest/v1/exec"):
			panic(http.ErrAbortHandler)
		default:
			writeJSON(w, http.StatusConflict, proto.Error{Error: "paused", Code: proto.CodeSandboxPaused})
		}
	}))
	s.addSandbox("sb1", "a")
	s.addSandbox("sb2", "a")
	for _, c := range []struct {
		method, path, body string
		status             int
		want               proto.ErrorDetail
	}{
		{"GET", "/v1/sandboxes/none", "", 404, proto.ErrorDetail{Code: "not_found", Message: "sandbox not found"}},
		{"POST", "/v1/sandboxes", "x", 400, proto.ErrorDetail{Code: "invalid_request", Message: "bad json: invalid character 'x' looking for beginning of value"}},
		{"POST", "/v1/sandboxes", "{}", 429, proto.ErrorDetail{Code: "quota_exceeded", Retryable: true, RetryAfterSec: 60, Limit: &proto.ErrorLimit{Name: "max_sandboxes", Max: 2, Used: 2}}},
		{"POST", "/v1/sandboxes/sb1/resume", "", 409, proto.ErrorDetail{Code: "sandbox_paused", Message: "node: paused"}},
		{"GET", "/v1/sandboxes/sb1/files?path=x", "", 404, proto.ErrorDetail{Code: "not_found", Message: "no such file"}},
		{"POST", "/v1/sandboxes/sb1/exec", "{}", 502, proto.ErrorDetail{Code: "unreachable"}}, // it may have run
		{"DELETE", "/v1/sandboxes/sb1", "", 409, proto.ErrorDetail{Code: "sandbox_paused", Message: "node: paused"}},
	} {
		plain := s.callWith("a", c.method, c.path, c.body, nil)
		asked := s.callWith("a", c.method, c.path, c.body, map[string]string{"X-Safepit-Errors": "structured"})
		if plain.Code != c.status || asked.Code != c.status {
			t.Errorf("%s %s: %d and %d, want %d", c.method, c.path, plain.Code, asked.Code, c.status)
			continue
		}
		// As a client from before reads it.
		old := decode[struct{ Error string }](t, plain.Body.String())
		got, _ := proto.ParseError(plain.Body.Bytes())
		again := decode[struct{ Error proto.ErrorDetail }](t, asked.Body.String()).Error
		if c.want.Message == "" {
			c.want.Message = old.Error
		}
		if old.Error == "" || !reflect.DeepEqual(got, c.want) || !reflect.DeepEqual(again, c.want) {
			t.Errorf("%s %s:\n%s%swant %+v", c.method, c.path, plain.Body, asked.Body, c.want)
		}
		if !strings.Contains(plain.Body.String(), `"retryable":`) {
			t.Errorf("%s %s does not say whether to try again: %s", c.method, c.path, plain.Body)
		}
	}
	// What is no JSON error, or too long for one, passes as it is.
	if rec := s.callWith("a", "GET", "/v1/sandboxes/sb1/status", "", nil); rec.Body.String() != "plain\n" {
		t.Errorf("a plain error: %q", rec.Body)
	}
	if rec := s.callWith("a", "GET", "/v1/sandboxes/sb1/procs", "", nil); rec.Body.Len() != maxProxiedError+len(`{"error":""}`)+1 {
		t.Errorf("a long error: %d bytes", rec.Body.Len())
	}
}

func TestLostNodeRetryable(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	s.addSandbox("sb1", "a")
	for call, want := range map[string]bool{
		"GET /v1/sandboxes/sb1/files": true, "PUT /v1/sandboxes/sb1/files": true, "POST /v1/sandboxes/sb1/pause": true,
		"POST /v1/sandboxes/sb1/fork": true, "POST /v1/sandboxes/sb1/exec": false, "POST /v1/sandboxes/sb1/procs/7/kill": false,
	} {
		method, path, _ := strings.Cut(call, " ")
		rec := s.callWith("a", method, path, "", nil)
		if d, ok := proto.ParseError(rec.Body.Bytes()); !ok || rec.Code != http.StatusBadGateway || d.Retryable != want {
			t.Errorf("%s: %d %s, want retryable %v", call, rec.Code, rec.Body, want)
		}
	}
}

// An app behind a preview answers as it wants.
func TestPreviewErrorsAreNotTouched(t *testing.T) {
	const own = `{"error":"mine"}`
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTeapot)
		io.WriteString(w, own)
	}))
	s.addSandbox("sb1", "a")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://80-sb1.safepit.test.local/", nil))
	if rec.Code != http.StatusTeapot || rec.Body.String() != own {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

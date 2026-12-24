package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// A direct-mode node advertising host:port without a scheme was accepted, and
// every proxied request to its sandboxes then panicked on the unparsable URL.
func TestRegisterRefusesUnusableNodeURL(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, func(c *Config) { c.JoinToken = "test-join" })
	register := func(url string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/internal/v1/nodes/register", strings.NewReader(`{"id":"n9","url":"`+url+`"}`))
		r.Header.Set("Authorization", "Bearer test-join")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	for _, u := range []string{"10.0.0.5:7070", "node1:7070", "ftp://node1", "http://", "http://%zz"} {
		if w := register(u); w.Code != http.StatusBadRequest {
			t.Errorf("url %q: got %d %s, want 400", u, w.Code, w.Body)
		}
	}
	if _, err := st.GetNode(t.Context(), "n9"); err == nil {
		t.Error("a refused node was stored")
	}
	if w := register("http://10.0.0.5:7070"); w.Code != http.StatusOK {
		t.Errorf("valid url: got %d %s", w.Code, w.Body)
	}
}

// A row stored by an older gateway must answer 502, not panic.
func TestProxyToNodeWithBadStoredURLIs502(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	w := httptest.NewRecorder()
	s.proxyToNode(w, httptest.NewRequest("GET", "/x", nil), newNodeConn("n9", "tok", "10.0.0.5:7070"), "/x", nil)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("got %d, want 502", w.Code)
	}
}

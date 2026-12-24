package gateway

import (
	"context"
	"net/http"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A node that cannot be reached is a gateway problem (502) on every route, not
// an internal error.
func TestUnreachableNodeIs502(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	ts := s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	if err := st.UpsertTemplate(t.Context(), store.Template{ID: "base"}); err != nil {
		t.Fatal(err)
	}
	ts.Close()
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/v1/sandboxes", `{}`},
		{"POST", "/v1/sandboxes/sb1/pause", ``},
		{"POST", "/v1/sandboxes/sb1/fork", ``},
		{"PUT", "/v1/sandboxes/sb1/egress", `{}`},
		{"POST", "/v1/sandboxes/sb1/exec", `{"cmd":["true"]}`},
	} {
		if w := s.call(context.Background(), "a", tc.method, tc.path, tc.body); w.Code != http.StatusBadGateway {
			t.Errorf("%s %s: %d %s, want 502", tc.method, tc.path, w.Code, w.Body)
		}
	}
}

// A node answers 401 when it does not know the gateway's token, as after a
// registration whose answer was lost. The caller's API key is fine: 401 would
// tell it otherwise.
func TestNodeRefusingTheGatewayIs502(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusUnauthorized, proto.Error{Error: "bad node token"})
	}))
	s.addSandbox("sb1", "a")
	if err := st.UpsertTemplate(t.Context(), store.Template{ID: "base"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/v1/sandboxes", `{}`},
		{"DELETE", "/v1/sandboxes/sb1", ``},
		{"POST", "/v1/sandboxes/sb1/pause", ``},
		{"POST", "/v1/sandboxes/sb1/fork", ``},
		{"PUT", "/v1/sandboxes/sb1/egress", `{}`},
		{"POST", "/v1/sandboxes/sb1/exec", `{"cmd":["true"]}`},
		{"GET", "/v1/sandboxes/sb1/files?path=/x", ``},
	} {
		if w := s.call(context.Background(), "a", tc.method, tc.path, tc.body); w.Code != http.StatusBadGateway {
			t.Errorf("%s %s: %d %s, want 502", tc.method, tc.path, w.Code, w.Body)
		}
	}
	// Nothing was made by the refused create and fork.
	list, err := st.ListSandboxes(t.Context(), "")
	if err != nil || len(list) != 1 {
		t.Errorf("records left: %+v (%v)", list, err)
	}
}

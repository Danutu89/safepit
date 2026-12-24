package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// A body over the limit is reported as such, not as malformed JSON.
func TestOversizedBodyIs413(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	for _, tc := range []struct {
		method, path string
		size         int
	}{
		{"POST", "/v1/sandboxes", 1 << 20},
		{"PUT", "/v1/sandboxes/sb1/egress", 1 << 20},
		{"POST", "/mcp/sb1", 8 << 20},
	} {
		body := `{"jsonrpc":"2.0","id":1,"method":"ping","template":"` + strings.Repeat("x", tc.size) + `"}`
		w := s.call(context.Background(), "a", tc.method, tc.path, body)
		if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "limit") {
			t.Errorf("%s %s: %d %.120s, want 413", tc.method, tc.path, w.Code, w.Body)
		}
	}
	if w := s.call(context.Background(), "a", "POST", "/v1/sandboxes", `{"template":`); w.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON: %d, want 400", w.Code)
	}
}

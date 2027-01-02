package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// withoutTemplate answers a create as a node that has no files of the template.
func withoutTemplate(name string) func(w http.ResponseWriter, r *http.Request) bool {
	return fail(http.StatusInternalServerError, fmt.Sprintf("template %q is not installed on the node (ref 6d831a78e245)", name), "POST /internal/v1/sandboxes")
}

// node-install.sh gives a node only the template base. One with the most room
// gets every create first, so the others must be asked too.
func TestCreateGoesToANodeWithTheTemplate(t *testing.T) {
	s, st, n := threeNodes(t)
	n[0].set(withoutTemplate("docker"))
	n[1].set(withoutTemplate("docker"))
	id := s.make("a", `{"template":"docker"}`)
	if sb, err := st.GetSandbox(t.Context(), id); err != nil || sb.NodeID != "n3" || n[2].count() != 1 {
		t.Errorf("%+v %v", sb, err)
	}

	for _, tc := range []struct {
		name   string
		refuse func()
		code   int
		says   string
	}{
		{"no node has it", func() { n[2].set(withoutTemplate("docker")) }, http.StatusInternalServerError, "is not installed on the node"},
		{"the one that has it is full, and says so", func() { n[2].set(noRoom("POST /internal/v1/sandboxes")) },
			http.StatusServiceUnavailable, `"retryable":true`},
		{"a full one was asked before those without it", func() {
			n[0].set(noRoom("POST /internal/v1/sandboxes"))
			n[2].set(withoutTemplate("docker"))
		}, http.StatusServiceUnavailable, `"retryable":true`},
		{"the one that has it is full by the records", func() {
			n[0].set(withoutTemplate("docker"))
			n[2].set(nil)
			s.changeNode("n3", func(x *store.Node) {
				x.Resources = storedResources(&proto.NodeResources{MemoryMiB: 100, MemoryOvercommit: 1})
			})
		}, http.StatusServiceUnavailable, `"retryable":true`},
	} { // in this order: each starts from what the one before left
		t.Run(tc.name, func(t *testing.T) {
			tc.refuse()
			rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{"template":"docker"}`)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.says) {
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
			st.only(t, "after all refused", id)
		})
	}
}

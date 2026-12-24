package e2e

import (
	"net/http"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// A fork ends when its parent would have: the same moment, not a new period,
// and never if the parent has none. The first node has room for two sandboxes,
// so the first fork stays on it and the second goes to the other node.
func TestForkInheritsExpiry(t *testing.T) {
	env := startMultiNode(t, []struct {
		id       string
		capacity int
		shared   bool
	}{{"node1", 2, true}, {"node2", 0, true}})
	c := env.api
	for _, timeout := range []int{3600, 0} {
		var parent proto.Sandbox
		if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{TimeoutSec: timeout}, &parent); code != http.StatusCreated {
			t.Fatalf("create: %d", code)
		}
		if parent.NodeID != "node1" {
			t.Fatalf("parent on %q, want node1", parent.NodeID)
		}
		ids := []string{parent.ID}
		for _, node := range []string{"node1", "node2"} {
			var child, got proto.Sandbox
			if code := c.do("POST", "/v1/sandboxes/"+parent.ID+"/fork", nil, &child); code != http.StatusCreated || child.NodeID != node {
				t.Fatalf("fork: %d on %q, want %q", code, child.NodeID, node)
			}
			c.do("GET", "/v1/sandboxes/"+child.ID, nil, &got)
			for _, sb := range []proto.Sandbox{child, got} {
				if (sb.ExpiresAt == nil) != (timeout == 0) || sb.ExpiresAt != nil && !sb.ExpiresAt.Equal(*parent.ExpiresAt) {
					t.Errorf("timeout_sec=%d, fork on %s: expires_at %v, parent %v", timeout, node, sb.ExpiresAt, parent.ExpiresAt)
				}
			}
			ids = append(ids, child.ID)
		}
		for _, id := range ids {
			if code := c.do("DELETE", "/v1/sandboxes/"+id, nil, nil); code != http.StatusNoContent {
				t.Fatalf("delete: %d", code)
			}
		}
	}
}

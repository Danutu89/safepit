package node

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// A sandbox whose owner allowed everything still does not reach what listens
// on the node's loopback, nor the cloud's metadata service.
func TestEgressNeverReachesTheNodeItself(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "a service of the node")
	}))
	defer up.Close()
	rt := newBindRuntime(t)
	n := New(Config{ID: "n1", Runtime: rt, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	defer n.Close()
	all := proto.EgressPolicy{AllowDomains: []string{"*"}, BlockPrivate: new(bool)}
	if _, err := n.Create(context.Background(), proto.NodeCreateRequest{ID: "sb1", Egress: &all}); err != nil {
		t.Fatal(err)
	}
	c := unixProxyClient(t, filepath.Join(rt.dir, "sb1.sock"))
	check := func(when string) {
		t.Helper()
		for _, u := range []string{up.URL, "http://169.254.169.254/latest/meta-data/"} {
			resp, err := c.Get(u)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s: GET %s = %d, want 403", when, u, resp.StatusCode)
			}
		}
	}
	check("created")
	if err := n.SetEgress("sb1", all); err != nil {
		t.Fatal(err)
	}
	check("policy replaced")
}

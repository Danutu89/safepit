package node

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// A fork starts with the environment, the random state and the CA of its
// source. When its agent can't be reached at that moment, the next request
// tells it who it is: else it would answer as its source for good, and its
// HTTPS requests would fail on a CA it does not know.
func TestGuestIsToldLaterWhatItMissed(t *testing.T) {
	policy := &proto.EgressPolicy{InterceptTLS: true}
	missed := map[string]func(ctx context.Context, n *Node) (string, error){
		"fork": func(ctx context.Context, n *Node) (string, error) {
			_, err := n.Fork(ctx, "sb1", "sb2")
			return "sb2", err
		},
		"new policy": func(ctx context.Context, n *Node) (string, error) {
			return "sb1", n.SetEgress("sb1", *policy)
		},
		"resume after a new policy": func(ctx context.Context, n *Node) (string, error) {
			if _, err := n.Pause(ctx, "sb1"); err != nil {
				return "", err
			}
			if err := n.SetEgress("sb1", *policy); err != nil {
				return "", err
			}
			_, err := n.Resume(ctx, "sb1")
			return "sb1", err
		},
	}
	for name, miss := range missed {
		t.Run(name, func(t *testing.T) {
			n, rt := newHookNode(t, Config{})
			ctx := context.Background()
			create := proto.NodeCreateRequest{ID: "sb1"}
			if name == "fork" {
				create.Egress = policy
			}
			if _, err := n.Create(ctx, create); err != nil {
				t.Fatal(err)
			}
			var away atomic.Bool
			var id string
			rt.dial = func(ctx context.Context) (net.Conn, error) {
				if away.Load() {
					return nil, errors.New("agent away")
				}
				target := id
				if target == "" {
					target = "sb1"
				}
				return rt.bindRuntime.Dial(ctx, target, proto.VsockControlPort)
			}
			n.sbx["sb1"].guestRT.CloseIdleConnections()
			away.Store(true)
			id, err := miss(ctx, n)
			if err != nil {
				t.Fatal(err)
			}
			away.Store(false)
			n.retellAfter = 0

			body := `{"cmd":["sh","-c","echo $SAFEPIT_SANDBOX_ID $NODE_EXTRA_CA_CERTS"]}`
			w := httptest.NewRecorder()
			n.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/internal/v1/sandboxes/"+id+"/guest/v1/exec", strings.NewReader(body)))
			out, _ := io.ReadAll(w.Body)
			if w.Code != http.StatusOK || !strings.Contains(string(out), id+" /etc/safepit/ca.pem") {
				t.Errorf("status %d: %s", w.Code, out)
			}
		})
	}
}

// A client that gives up quickly must not keep a fork with what it has from
// its source: telling it goes on without the client.
func TestGuestIsToldAlthoughTheCallerLeft(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	if _, err := n.Create(context.Background(), proto.NodeCreateRequest{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	n.retellAfter = 0
	e := n.sbx["sb1"]
	e.op.Lock()
	defer e.op.Unlock()
	e.guestStale = true
	left, leave := context.WithCancel(context.Background())
	leave()
	if err := n.ensureRunning(left, e); err != nil {
		t.Fatal(err)
	}
	if e.guestStale {
		t.Error("the guest was not told because the caller left")
	}
}

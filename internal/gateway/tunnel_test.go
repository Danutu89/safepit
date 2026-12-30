package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/store"
)

// The gateway answers the guest's pings itself, and the client never sees
// them: a ping that reached a client would end its tunnel, a missing pong the
// guest's end.
func TestTunnelAnswersPings(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	ctx := t.Context()
	if err := st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready", Capacity: 10, LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSandbox(ctx, store.Sandbox{ID: "sbtunnel", OwnerID: "a", TemplateID: "base", NodeID: "n1", Runtime: "local", State: proto.StateRunning, APIKeyID: s.keyID("a")}); err != nil {
		t.Fatal(err)
	}
	pongs := make(chan int, 1)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/sandboxes/sbtunnel/guest/v1/tcp/22" {
			http.NotFound(w, r)
			return
		}
		conn, err := ptywire.Upgrade(w, r, ptywire.TCPProtocol)
		if err != nil {
			return
		}
		defer conn.Close()
		n := 0
		for i := range 3 {
			ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPPing})
			f, err := ptywire.Read(conn)
			if err != nil || f.Type != ptywire.TCPPong {
				break
			}
			n = i + 1
		}
		pongs <- n
		ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPData, Data: []byte("after the pings")})
		ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPEnd})
		io.Copy(io.Discard, conn)
	}))
	defer node.Close()
	s.nodes.put(newNodeConn("n1", "tok", node.URL))
	gw := httptest.NewServer(s.Handler())
	defer gw.Close()

	c, err := client.New(client.Config{BaseURL: gw.URL, APIKey: s.keys["a"]})
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tun, err := c.OpenTunnel(cctx, "sbtunnel", 22)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	got, err := io.ReadAll(tun)
	if err != nil || string(got) != "after the pings" {
		t.Fatalf("the client got %q, %v", got, err)
	}
	if n := <-pongs; n != 3 {
		t.Fatalf("pongs: %d of 3", n)
	}
}

package e2e

import (
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// previewGet asks for a port of a sandbox without any key, as a browser would.
func (a *api) previewGet(id, port string, ws bool) (int, string) {
	a.t.Helper()
	req, err := http.NewRequest("GET", a.base+"/", nil)
	if err != nil {
		a.t.Fatal(err)
	}
	req.Host = port + "-" + id + ".safepit.safepit-test.local"
	if ws {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A preview of port 22 wakes nothing; one of another port does.
func TestPreviewOfSSHWakesNothing(t *testing.T) {
	_, c := start(t, app.Config{IdleTimeout: 150 * time.Millisecond, TickInterval: 25 * time.Millisecond})
	id := createSandbox(t, c)
	waitState(t, c, id, proto.StatePaused, 5*time.Second)
	for i := range 20 {
		if code, body := c.previewGet(id, "22", i%2 == 1); code != http.StatusBadRequest {
			t.Fatalf("port 22: %d %s", code, body)
		}
		var sb proto.Sandbox
		if c.do("GET", "/v1/sandboxes/"+id, nil, &sb); sb.State != proto.StatePaused {
			t.Fatalf("the sandbox is %s", sb.State)
		}
	}
	if code, body := c.previewGet(id, "1", false); code != http.StatusBadGateway {
		t.Fatalf("port 1: %d %s", code, body)
	}
	var sb proto.Sandbox
	if c.do("GET", "/v1/sandboxes/"+id, nil, &sb); sb.State != proto.StateRunning {
		t.Fatalf("after a preview of port 1 the sandbox is %s", sb.State)
	}
}

// What listens on port 22 gets nothing from previews, and everything from a
// tunnel. A terminal has nothing to do with the port.
func TestSSHPortOnlyThroughATunnel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:22")
	if err != nil {
		t.Skip("needs port 22: ", err)
	}
	defer ln.Close()
	var conns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() {
				defer c.Close()
				io.WriteString(c, "SSH-2.0-test\r\n")
				io.Copy(io.Discard, c)
			}()
		}
	}()
	for _, direct := range []bool{false, true} {
		conns.Store(0)
		env := startHA(t, haOpts{directNode: direct})
		id := createSandbox(t, env.apiA)
		for _, a := range []*api{env.apiA, env.apiB} { // and through the relay
			for _, ws := range []bool{false, true} {
				if code, body := a.previewGet(id, "22", ws); code != http.StatusBadRequest {
					t.Errorf("preview, WebSocket %v: %d %s", ws, code, body)
				}
			}
			if n := conns.Swap(0); n != 0 {
				t.Errorf("previews made %d connections to port 22", n)
			}
			tun, err := a.openTunnel(id, 22)
			if err != nil {
				t.Fatal(err)
			}
			b := make([]byte, len("SSH-2.0-test\r\n"))
			if _, err := io.ReadFull(tun, b); err != nil || string(b) != "SSH-2.0-test\r\n" {
				t.Errorf("tunnel: %q, %v", b, err)
			}
			tun.Close()
			if n := conns.Swap(0); n != 1 {
				t.Errorf("a tunnel made %d connections to port 22", n)
			}
			ptyRoundTrip(t, a, id)
		}
	}
}

package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/ws"
)

// fakeTunnelGateway is a gateway whose sandbox side ends at once: it sends
// TCPEnd, then serve has the connection, reading what the client sends.
func fakeTunnelGateway(t *testing.T, serve func(c *ws.Conn)) *Client {
	t.Helper()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, 2*ptywire.MaxData)
		if err != nil {
			return
		}
		defer c.Close(ws.CloseNormal, "")
		if err := c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.TCPEnd})); err != nil {
			return
		}
		serve(c)
	}))
	t.Cleanup(gw.Close)
	c, err := New(Config{BaseURL: gw.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func shortKeepAlive(t *testing.T, d time.Duration) {
	old := tunnelKeepAlive
	tunnelKeepAlive = d
	t.Cleanup(func() { tunnelKeepAlive = old })
}

func openEnded(t *testing.T, c *Client) *Tunnel {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	tun, err := c.OpenTunnel(ctx, "sb", 22)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tun.Close() })
	if n, err := tun.Read(make([]byte, 1)); n != 0 || err == nil || err.Error() != "EOF" {
		t.Fatalf("read: %d %v, want EOF", n, err)
	}
	return tun
}

// After the sandbox's side has ended, the client still sends for as long as
// it likes: the keepalive keeps seeing the gateway, so it doesn't drop it.
func TestTunnelUploadOutlivesKeepAliveAfterEnd(t *testing.T) {
	shortKeepAlive(t, 20*time.Millisecond)
	got := make(chan int, 1)
	c := fakeTunnelGateway(t, func(c *ws.Conn) {
		n := 0
		defer func() { got <- n }()
		for {
			b, _, err := c.Read()
			if err != nil {
				return
			}
			f, err := ptywire.Parse(b)
			if err != nil || f.Type == ptywire.TCPEnd {
				return
			}
			n += len(f.Data)
		}
	})
	tun := openEnded(t, c)
	// 30 keepalive intervals: the keepalive drops a peer after 3 silent ones.
	for i := range 60 {
		if _, err := tun.Write([]byte("x")); err != nil {
			t.Fatalf("write %d, %v after the sandbox's end: %v", i, time.Duration(i)*10*time.Millisecond, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tun.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-got:
		if n != 60 {
			t.Fatalf("the gateway got %d bytes of 60", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the gateway never got the client's end")
	}
	if err := tun.Wait(); err != nil {
		t.Fatalf("wait after a normal end: %v", err)
	}
}

// An error that ends the tunnel after the sandbox's side has ended is the
// tunnel's: Wait and the next Write say it.
func TestTunnelErrorAfterEndIsKept(t *testing.T) {
	c := fakeTunnelGateway(t, func(c *ws.Conn) {
		if _, _, err := c.Read(); err != nil {
			return
		}
		c.Close(ws.ClosePolicy, "the API key was revoked")
	})
	tun := openEnded(t, c)
	if _, err := tun.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- tun.Wait() }()
	select {
	case err := <-waited:
		if err == nil || err.Error() != "the API key was revoked" {
			t.Fatalf("wait: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the tunnel's end is never seen")
	}
	if _, err := tun.Write([]byte("y")); err == nil || err.Error() != "the API key was revoked" {
		t.Fatalf("write after the end: %v", err)
	}
	if err := tun.CloseWrite(); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("close write after the end: %v", err)
	}
}

// Closing the tunnel here is no error of its own.
func TestTunnelWaitAfterClose(t *testing.T) {
	c := fakeTunnelGateway(t, func(c *ws.Conn) {
		for {
			if _, _, err := c.Read(); err != nil {
				return
			}
		}
	})
	tun := openEnded(t, c)
	tun.Close()
	waited := make(chan error, 1)
	go func() { waited <- tun.Wait() }()
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("wait after Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Wait after Close doesn't return")
	}
	if _, err := tun.Write([]byte("x")); err == nil {
		t.Fatal("write after Close works")
	}
}

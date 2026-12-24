package node

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

func joiningNode(t *testing.T) *Node {
	t.Helper()
	rt, err := runtime.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := New(Config{ID: "node1", Runtime: rt, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(func() { n.Close() })
	return n
}

// A heartbeat must not leave its connection open behind it, on the node and on
// the gateway.
func TestHeartbeatsDoNotPileUpConnections(t *testing.T) {
	const beats = 30
	var open, seen atomic.Int32
	enough := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/v1/nodes/register", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(proto.RegisterNodeResponse{NodeToken: "t", HeartbeatIntervalMs: 5})
	})
	mux.HandleFunc("POST /internal/v1/nodes/node1/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		if seen.Add(1) == beats {
			close(enough)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	srv.Start()
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := joiningNode(t).Join(ctx, JoinConfig{GatewayURL: srv.URL, JoinToken: "j", AdvertiseURL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-enough:
	case <-time.After(10 * time.Second):
		t.Fatalf("only %d heartbeats", seen.Load())
	}
	if got := open.Load(); got > 5 { // the one in use and any still closing
		t.Errorf("%d connections open after %d heartbeats", got, beats)
	}
}

// A gateway (or a balancer before it) that takes the connection and never
// answers must not hold a tunnel slot for good.
func TestDialTunnelGivesUpOnASilentGateway(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // accepted by the kernel, read by nobody
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	n := joiningNode(t)
	n.installTokens("t", "")
	dial := func(t *testing.T, ctx context.Context, wait time.Duration) error {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			c, err := n.dialTunnel(ctx, JoinConfig{GatewayURL: "http://" + ln.Addr().String(), handshake: wait})
			if err == nil {
				c.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("still waiting for the gateway's answer")
			return nil
		}
	}
	t.Run("timeout", func(t *testing.T) {
		if err := dial(t, t.Context(), 50*time.Millisecond); err == nil {
			t.Error("a tunnel without an answer")
		}
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(50*time.Millisecond, cancel)
		if err := dial(t, ctx, time.Hour); err == nil {
			t.Error("a tunnel without an answer")
		}
	})
}

// The handshake's deadline must not stay on a parked tunnel.
func TestTunnelOutlivesItsHandshakeDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	const wait = 300 * time.Millisecond
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var req strings.Builder
		b := make([]byte, 1)
		for !strings.HasSuffix(req.String(), "\r\n\r\n") {
			if _, err := c.Read(b); err != nil {
				return
			}
			req.Write(b)
		}
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+TunnelUpgrade+"\r\n\r\n")
		time.Sleep(wait + 100*time.Millisecond)
		io.WriteString(c, "x")
	}()
	n := joiningNode(t)
	n.installTokens("t", "")
	c, err := n.dialTunnel(t.Context(), JoinConfig{GatewayURL: "http://" + ln.Addr().String(), handshake: wait})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
		t.Errorf("parked tunnel: %v", err)
	}
}

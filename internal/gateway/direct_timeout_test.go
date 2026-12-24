package gateway

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"
)

// blackhole returns the address of a listener that drops new connections, like
// a node whose machine is off or behind a firewall.
func blackhole(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	raw, err := ln.(*net.TCPListener).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	raw.Control(func(fd uintptr) { err = syscall.Listen(int(fd), 1) })
	if err != nil {
		t.Fatal(err)
	}
	// Nobody accepts: once the queue is full, the kernel ignores the rest.
	for range 200 {
		c, err := net.DialTimeout("tcp", ln.Addr().String(), 200*time.Millisecond)
		if err != nil {
			return ln.Addr().String()
		}
		t.Cleanup(func() { c.Close() })
	}
	t.Skip("this kernel keeps accepting connections past the queue")
	return ""
}

func setDirectTimeout(t *testing.T, d time.Duration) {
	old := directConnectTimeout
	directConnectTimeout = d
	t.Cleanup(func() { directConnectTimeout = old })
}

// A node that doesn't answer the connection must not hold the request for the
// minutes the kernel takes to give up, nor forever in the TLS handshake.
func TestDirectNodeConnectIsBounded(t *testing.T) {
	setDirectTimeout(t, 100*time.Millisecond)
	silent, err := net.Listen("tcp", "127.0.0.1:0") // accepts, never speaks TLS
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()

	for name, base := range map[string]string{
		"dial": "http://" + blackhole(t),
		"tls":  "https://" + silent.Addr().String(),
	} {
		nc := newNodeConn("n", "tok", base)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := nc.do(ctx, http.MethodGet, "/", nil, nil)
		if err == nil {
			t.Errorf("%s: the call succeeded", name)
		}
		if ctx.Err() != nil {
			t.Errorf("%s: still waiting for the node after 3 s", name)
		}
		cancel()
		nc.close()
	}
}

// Only connecting is bounded: an exec may stay silent for as long as it runs.
func TestDirectNodeResponseIsUnbounded(t *testing.T) {
	setDirectTimeout(t, 50*time.Millisecond)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(4 * directConnectTimeout)
		w.(http.Flusher).Flush()
		time.Sleep(4 * directConnectTimeout)
		io.WriteString(w, "done")
	}))
	defer node.Close()
	nc := newNodeConn("n", "tok", node.URL)
	defer nc.close()
	resp, err := nc.client.Get(nc.base)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "done" {
		t.Fatalf("got %q, %v", b, err)
	}
}

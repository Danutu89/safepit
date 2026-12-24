package guest

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestEgressForwarder(t *testing.T) {
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var dialed atomic.Int32
	fwd := NewEgressForwarder(ln, func(ctx context.Context) (net.Conn, error) {
		dialed.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, "tcp", echoLn.Addr().String())
	})

	c, err := net.Dial("tcp", fwd.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo: %q %v", buf, err)
	}
	if dialed.Load() != 1 {
		t.Fatalf("want 1 upstream dial, got %d", dialed.Load())
	}

	// Half-close propagates EOF to the echo server, which closes its side.
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := c.Read(buf); err != io.EOF {
		t.Fatalf("want EOF after half-close, got n=%d err=%v", n, err)
	}

	// An active connection is torn down by Close, and the listener stops.
	addr := fwd.Addr().String()
	c2, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.Write([]byte("stay")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c2, buf); err != nil {
		t.Fatal(err)
	}
	if err := fwd.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fwd.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if c3, err := net.DialTimeout("tcp", addr, 500*time.Millisecond); err == nil {
		c3.Close()
		t.Fatal("listener still accepting after Close")
	}
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c2.Read(buf); err == nil {
		t.Fatal("active connection still open after Close")
	}
	c2.Close()
}

func TestEgressEnv(t *testing.T) {
	existing := map[string]string{"HTTP_PROXY": "http://corp:8080", "NO_PROXY": "internal"}
	env := EgressEnv("http://127.0.0.1:3128", func(k string) (string, bool) {
		v, ok := existing[k]
		return v, ok
	})
	if _, ok := env["HTTP_PROXY"]; ok {
		t.Fatal("HTTP_PROXY already set must not be overridden")
	}
	if _, ok := env["NO_PROXY"]; ok {
		t.Fatal("NO_PROXY already set must not be overridden")
	}
	for _, k := range []string{"HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if env[k] != "http://127.0.0.1:3128" {
			t.Fatalf("%s = %q", k, env[k])
		}
	}
	all := EgressEnv("http://127.0.0.1:3128", func(string) (string, bool) { return "", false })
	if all["HTTP_PROXY"] != "http://127.0.0.1:3128" || all["NO_PROXY"] != "localhost,127.0.0.1" {
		t.Fatalf("unexpected env: %v", all)
	}
}

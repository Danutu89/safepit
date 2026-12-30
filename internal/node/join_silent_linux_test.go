package node

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// When the gateway stops answering on the parked tunnels, the node opens others
// soon, but keeps the first ones: a request that went into one of them during
// an outage is served when the network is back.
func TestSilentTunnelsGetReplacements(t *testing.T) {
	const idle = 2
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	tunnels := make(chan net.Conn, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
				c.Close()
				continue
			}
			io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+TunnelUpgrade+"\r\n\r\n")
			tunnels <- c
		}
	}()
	next := func() net.Conn {
		t.Helper()
		select {
		case c := <-tunnels:
			t.Cleanup(func() { c.Close() })
			return c
		case <-time.After(20 * time.Second): // it was 155 s
			t.Fatal("the node opened no tunnel")
			return nil
		}
	}

	n := joiningNode(t)
	n.installTokens("t", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go n.tunnelPool(ctx, JoinConfig{GatewayURL: "http://" + ln.Addr().String()}, idle)

	var first []net.Conn
	for range idle {
		c := next()
		time.Sleep(50 * time.Millisecond) // the node's kernel has the answer
		mute(t, c, true)
		first = append(first, c)
	}
	for range idle {
		next()
	}
	select {
	case c := <-tunnels:
		c.Close()
		t.Error("more tunnels than were silent")
	case <-time.After(2 * claimPoll):
	}

	c := first[0]
	if _, err := io.WriteString(c, "\x01GET /internal/v1/info HTTP/1.1\r\nHost: tunnel\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	mute(t, c, false)
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("the request sent during the outage: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized { // it has no token
		t.Errorf("the request sent during the outage: %s", resp.Status)
	}
}

// mute makes the kernel drop what arrives for c before it answers, or stop
// doing so: nothing here is sent with a TTL of 255.
func mute(t *testing.T, c net.Conn, on bool) {
	t.Helper()
	raw, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	minTTL := 0
	if on {
		minTTL = 255
	}
	var serr error
	err = raw.Control(func(fd uintptr) {
		serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MINTTL, minTTL)
	})
	if err != nil || serr != nil {
		t.Fatal(err, serr)
	}
}

// Looking at a parked tunnel every second must not spoil its TLS session.
func TestParkedTLSTunnelIsStillReadAfterPolls(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+TunnelUpgrade+"\r\n\r\n")
		time.Sleep(2*claimPoll + claimPoll/2)
		io.WriteString(c, "\x01GET /internal/v1/info HTTP/1.1\r\nHost: tunnel\r\n\r\n")
		c.SetReadDeadline(time.Now().Add(10 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			got <- err.Error()
			return
		}
		got <- resp.Status
	}))
	defer srv.Close()
	n := joiningNode(t)
	n.installTokens("t", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go n.tunnelPool(ctx, JoinConfig{GatewayURL: srv.URL, TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig}, 1)
	select {
	case status := <-got:
		if status != "401 Unauthorized" { // it has no token
			t.Errorf("answer of the tunnel: %s", status)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("no tunnel")
	}
}

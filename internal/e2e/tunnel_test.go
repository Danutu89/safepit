package e2e

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (a *api) openTunnel(id string, port int) (*client.Tunnel, error) {
	a.t.Helper()
	c, err := client.New(client.Config{BaseURL: a.base, APIKey: a.key, HTTPClient: a.hc})
	if err != nil {
		a.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	a.t.Cleanup(cancel)
	return c.OpenTunnel(ctx, id, port)
}

// hashServer answers each connection, once the client has closed its side,
// with the SHA-256 of what it got. The local runtime's sandboxes share the
// host's loopback, so it stands for a server in the sandbox.
func hashServer(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				h := sha256.New()
				if _, err := io.Copy(h, c); err == nil {
					io.WriteString(c, hex.EncodeToString(h.Sum(nil)))
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// tunnelRoundTrip sends a few MiB through a tunnel, closes its side, and checks
// the hash the server answers with after that: both half-closes, end to end.
func tunnelRoundTrip(t *testing.T, a *api, id string, port int) {
	t.Helper()
	tun, err := a.openTunnel(id, port)
	if err != nil {
		t.Fatalf("open tunnel: %v", err)
	}
	defer tun.Close()
	data := make([]byte, 3<<20+7)
	rand.Read(data)
	sum := sha256.Sum256(data)
	sent := make(chan error, 1)
	go func() {
		_, err := tun.Write(data)
		if err == nil {
			err = tun.CloseWrite()
		}
		sent <- err
	}()
	got, err := io.ReadAll(tun)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := <-sent; err != nil {
		t.Fatalf("write: %v", err)
	}
	if string(got) != hex.EncodeToString(sum[:]) {
		t.Fatalf("the server got %q, want %x", got, sum)
	}
}

func TestTunnelDirectNode(t *testing.T) {
	env := startHA(t, haOpts{directNode: true})
	tunnelRoundTrip(t, env.apiA, createSandbox(t, env.apiA), hashServer(t))
}

func TestTunnelNodeTunnelAndRelay(t *testing.T) {
	env := startHA(t, haOpts{})
	id, port := createSandbox(t, env.apiA), hashServer(t)
	tunnelRoundTrip(t, env.apiA, id, port) // through the node's tunnel
	tunnelRoundTrip(t, env.apiB, id, port) // and through the other replica first
}

// The server speaks first and closes its side; the client still sends after
// that, and its data gets there.
func TestTunnelServerEndsFirst(t *testing.T) {
	_, c := start(t, app.Config{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.WriteString(conn, "SSH-2.0-banner\r\n")
		conn.(*net.TCPConn).CloseWrite()
		b, _ := io.ReadAll(conn)
		got <- string(b)
	}()
	tun, err := c.openTunnel(createSandbox(t, c), ln.Addr().(*net.TCPAddr).Port)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	b, err := io.ReadAll(tun)
	if err != nil || string(b) != "SSH-2.0-banner\r\n" {
		t.Fatalf("from the server: %q %v", b, err)
	}
	if _, err := io.WriteString(tun, "after its end"); err != nil {
		t.Fatal(err)
	}
	tun.CloseWrite()
	select {
	case s := <-got:
		if s != "after its end" {
			t.Fatalf("the server got %q", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server never got the client's end")
	}
}

func TestTunnelWakesSandbox(t *testing.T) {
	_, c := start(t, app.Config{IdleTimeout: 150 * time.Millisecond, HibernateAfter: 150 * time.Millisecond, TickInterval: 25 * time.Millisecond})
	id, port := createSandbox(t, c), hashServer(t)
	waitState(t, c, id, proto.StateHibernated, 5*time.Second)
	tunnelRoundTrip(t, c, id, port)

	// An open tunnel keeps the sandbox awake, long past its idle timeout,
	// with nothing going through; one that is closed does not.
	tun, err := c.openTunnel(id, port)
	if err != nil {
		t.Fatal(err)
	}
	for range 8 {
		time.Sleep(100 * time.Millisecond)
		var st proto.Sandbox
		if c.do("GET", "/v1/sandboxes/"+id, nil, &st); st.State != proto.StateRunning {
			t.Fatalf("with a tunnel open: %s", st.State)
		}
	}
	tun.Close()
	waitState(t, c, id, proto.StateHibernated, 5*time.Second)
}

func TestTunnelRefusals(t *testing.T) {
	a, c := start(t, app.Config{})
	id := createSandbox(t, c)
	status := func(err error) (int, string) {
		var e *client.APIError
		if errors.As(err, &e) {
			return e.StatusCode, e.Message
		}
		return 0, ""
	}
	port := hashServer(t)
	other := *c
	var err error
	if other.key, err = a.Gateway.CreateAPIKey(context.Background(), "someone-else", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.openTunnel(id, port); func() bool { code, _ := status(err); return code != http.StatusNotFound }() {
		t.Errorf("another owner: %v", err)
	}
	var tok struct {
		Token string `json:"token"`
	}
	if code := c.do("POST", "/v1/sandboxes/"+id+"/mcp-token", map[string]any{}, &tok); code/100 != 2 || tok.Token == "" {
		t.Fatalf("mcp token: %d", code)
	}
	bound := *c
	bound.key = tok.Token
	if _, err := bound.openTunnel(id, port); func() bool { code, _ := status(err); return code != http.StatusForbidden }() {
		t.Errorf("a token of the sandbox's MCP endpoint: %v", err)
	}
	if code := c.do("GET", "/v1/sandboxes/"+id+"/tunnel/22", nil, nil); code != http.StatusUpgradeRequired {
		t.Errorf("a plain GET: %d", code)
	}
	for _, p := range []string{"0", "65536", "ssh", "022"} {
		if code := c.do("GET", "/v1/sandboxes/"+id+"/tunnel/"+p, nil, nil); code != http.StatusBadRequest {
			t.Errorf("port %q: %d", p, code)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	_, err = c.openTunnel(id, closed)
	if code, msg := status(err); code != http.StatusBadGateway || !strings.Contains(msg, "nothing is listening on port "+strconv.Itoa(closed)) {
		t.Errorf("a closed port: %d %q (%v)", code, msg, err)
	}
}

// A key revoked while its tunnel is open closes the tunnel at the next check.
func TestTunnelEndsWithItsKey(t *testing.T) {
	a, c := start(t, app.Config{TunnelKeyCheck: 50 * time.Millisecond})
	id := createSandbox(t, c)
	tun, err := c.openTunnel(id, hashServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	if _, err := tun.Write([]byte("still open")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	k, err := a.Store.LookupAPIKey(ctx, store.HashKey(c.key))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.RevokeAPIKey(ctx, k.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() { _, err := io.ReadAll(tun); read <- err }()
	select {
	case err := <-read:
		if err == nil || !strings.Contains(err.Error(), "revoked") {
			t.Fatalf("after the revocation: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the tunnel stayed open with its key revoked")
	}
}

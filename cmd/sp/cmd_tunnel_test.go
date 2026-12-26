package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/ws"
	"golang.org/x/crypto/ssh"
)

// hashListener answers each connection, once the client closed its side, with
// the SHA-256 of what it got. The local runtime shares the host's loopback.
func hashListener(t *testing.T) int {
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

func hashOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// stdin to the port and the answer on stdout, and nothing else there; with the
// id as ssh gives it (%h), and as it is.
func TestCLITunnelStdio(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t)
	port := strconv.Itoa(hashListener(t))
	in := strings.Repeat("through the tunnel\n", 20000)
	for _, host := range []string{id + ".safepit", id} {
		stdout, stderr, err := runCLI(t, in, func() error { return cmdTunnel([]string{host, port}) })
		if err != nil || stdout != hashOf(in) || stderr != "" {
			t.Fatalf("%s: err=%v stdout=%q stderr=%q", host, err, stdout, stderr)
		}
	}
	_, _, err := runCLI(t, "", func() error { return cmdTunnel([]string{id, "70000"}) })
	if err == nil || !strings.Contains(err.Error(), "bad port") {
		t.Errorf("a bad port: %v", err)
	}
	_, _, err = runCLI(t, "", func() error { return cmdTunnel([]string{id}) })
	if err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("no port: %v", err)
	}
}

// --listen takes loopback addresses only, and refuses the others before
// anything else.
func TestCLITunnelListenLoopbackOnly(t *testing.T) {
	setupTestHome(t)
	for _, addr := range []string{"0.0.0.0:0", ":0", "[::]:0", "192.168.1.10:0", "example.com:0", "127.0.0.1"} {
		_, _, err := runCLI(t, "", func() error { return cmdTunnel([]string{"--listen", addr, "sb", "22"}) })
		if err == nil || !strings.Contains(err.Error(), "--listen") {
			t.Errorf("%q: %v", addr, err)
		}
	}
	for addr, want := range map[string]string{"127.0.0.1:8022": "127.0.0.1:8022", "localhost:0": "127.0.0.1:0", "[::1]:0": "[::1]:0", "127.0.0.2:1": "127.0.0.2:1"} {
		if got, err := loopbackAddr(addr); err != nil || got != want {
			t.Errorf("%q: %q %v", addr, got, err)
		}
	}
}

// Each connection to the local port gets a tunnel of its own.
func TestCLITunnelListen(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t)
	port := hashListener(t)
	c, err := cliNewClient(a.URL, a.APIKey)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serveTunnels(ctx, c, ln, id, port) }()
	for i := range 3 {
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		msg := strings.Repeat("x", 1000*(i+1))
		io.WriteString(conn, msg)
		conn.(*net.TCPConn).CloseWrite()
		conn.SetDeadline(time.Now().Add(20 * time.Second))
		b, err := io.ReadAll(conn)
		conn.Close()
		if err != nil || string(b) != hashOf(msg) {
			t.Fatalf("connection %d: %q %v", i, b, err)
		}
	}
	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveTunnels didn't stop with its context")
	}
}

// resetListener takes one byte from each connection, then resets it: the
// tunnel to it ends with an error.
func resetListener(t *testing.T) int {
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
			io.ReadFull(c, make([]byte, 1))
			c.(*net.TCPConn).SetLinger(0)
			c.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// A tunnel that ends with an error says so at once, with stdin still open, as
// it is in a terminal.
func TestCLITunnelErrorDoesNotWaitForStdin(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t)
	port := strconv.Itoa(resetListener(t))
	pr, pw := io.Pipe()
	defer pw.Close()
	go pw.Write([]byte("x"))
	oldIn, oldOut, oldErr := cliIn, cliOut, cliErr
	defer func() { cliIn, cliOut, cliErr = oldIn, oldOut, oldErr }()
	cliIn, cliOut, cliErr = pr, io.Discard, io.Discard
	done := make(chan error, 1)
	go func() { done <- cmdTunnel([]string{id, port}) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "the connection to port "+port) {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(10 * time.Second):
		pw.Close()
		<-done
		t.Fatal("the command waits for stdin after the tunnel ended with an error")
	}
}

// lockedBuffer is a stderr that a test reads while a command writes to it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Over --listen, the error is printed and the local connection closed both
// ways, though the local side neither sends nor closes.
func TestCLITunnelListenErrorClosesConnection(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t)
	c, err := cliNewClient(a.URL, a.APIKey)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var stderr lockedBuffer
	oldErr := cliErr
	cliErr = &stderr
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	port := resetListener(t)
	go func() { served <- serveTunnels(ctx, c, ln, id, port) }()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		conn.Close()
		cancel()
		<-served
		cliErr = oldErr
	}()
	io.WriteString(conn, "x")
	for i := 0; !strings.Contains(stderr.String(), "the connection to port "); i++ {
		if i == 250 {
			t.Fatalf("no reason while the local side is idle; stderr %q", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A half-closed connection would take every byte.
	for i := 0; ; i++ {
		if _, err := conn.Write([]byte("y")); err != nil {
			return
		}
		if i == 250 {
			t.Fatal("the local connection still takes data after the tunnel's error")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// --ssh says what is missing: the key, or an SSH server in the sandbox.
func TestCLITunnelSSHErrors(t *testing.T) {
	a := startCLIApp(t)
	loginCLI(t, a)
	id := createCLI(t)
	home, _ := os.UserHomeDir()
	_, _, err := runCLI(t, "", func() error { return cmdTunnel([]string{"--ssh", id + ".safepit", "22"}) })
	if err == nil || !strings.Contains(err.Error(), "sp ssh-config") {
		t.Errorf("without a key: %v", err)
	}
	// A key without its .pub: the public half comes from the private key.
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(home, "k")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	pub, err := sshPublicKey(keyPath)
	if err != nil || !strings.HasPrefix(pub, "ssh-ed25519 ") {
		t.Fatalf("public key: %q %v", pub, err)
	}
	// The local runtime's sandbox has no dev-ssh.
	_, _, err = runCLI(t, "", func() error { return cmdTunnel([]string{"--ssh", "--identity", keyPath, id, "22"}) })
	if err == nil || !strings.Contains(err.Error(), "has no SSH server") || !strings.Contains(err.Error(), "coding-agent, desktop, navi or t3os") {
		t.Errorf("a template without SSH: %v", err)
	}
}

// An error that ends the tunnel after the sandbox's side has ended is said at
// once too, while the local side has nothing more to send, as a terminal's
// stdin.
func TestCLITunnelErrorAfterTheSandboxsEnd(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, 2*ptywire.MaxData)
		if err != nil {
			return
		}
		if err := c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.TCPEnd})); err != nil {
			return
		}
		if _, _, err := c.Read(); err != nil {
			return
		}
		c.Close(ws.ClosePolicy, "the API key was revoked")
	}))
	defer gw.Close()
	c, err := cliNewClient(gw.URL, "k")
	if err != nil {
		t.Fatal(err)
	}
	tun, err := c.OpenTunnel(t.Context(), "sb", 22)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	pr, pw := io.Pipe()
	go pw.Write([]byte("x"))
	done := make(chan error, 1)
	go func() { done <- pipeTunnel(tun, stdioConn{pr, io.Discard}, func() {}) }()
	select {
	case err := <-done:
		pw.Close()
		if err == nil || err.Error() != "the API key was revoked" {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(10 * time.Second):
		pw.Close()
		<-done
		t.Fatal("the tunnel's error after the sandbox's end is not seen while stdin is open")
	}
}

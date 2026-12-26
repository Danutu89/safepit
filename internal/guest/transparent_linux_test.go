package guest

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// inOwnNetwork runs the test again in a network namespace with only a
// loopback, as a VM has. It reports whether this is that run.
func inOwnNetwork(t *testing.T) bool {
	t.Helper()
	if os.Getenv("SAFEPIT_TEST_OWN_NETWORK") == "1" {
		if err := bringUpLoopback(); err != nil {
			t.Fatal(err)
		}
		return true
	}
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	cmd := exec.Command("/proc/self/exe", "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), "SAFEPIT_TEST_OWN_NETWORK=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNET}
	out, err := cmd.CombinedOutput()
	if errors.Is(err, unix.EPERM) {
		t.Skip("needs CAP_SYS_ADMIN")
	}
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Contains(string(out), "--- SKIP") {
		t.Skipf("in the namespace:\n%s", out)
	}
	return false
}

func TestTransparentEgress(t *testing.T) {
	if !inOwnNetwork(t) {
		return
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	if c, err := d.Dial("tcp", "1.1.1.1:443"); err == nil {
		c.Close()
		t.Fatal("the namespace has a way out already")
	}

	dial, asked := connectProxy(t)
	tr, err := StartTransparentEgress(dial)
	if errors.Is(err, unix.EPERM) {
		t.Skip("needs CAP_BPF and CAP_NET_ADMIN: ", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	resolver := &net.Resolver{PreferGo: true}
	lookup := func(server, name string) string {
		t.Helper()
		resolver.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, server)
		}
		ips, err := resolver.LookupIP(t.Context(), "ip", name)
		if err != nil || len(ips) != 1 {
			t.Fatalf("%s at %s: %v, %v", name, server, ips, err)
		}
		return ips[0].String()
	}
	greeting := func(addr, want string) {
		t.Helper()
		c, err := d.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("%s: %v", addr, err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(c, "ping")
		c.(*net.TCPConn).CloseWrite()
		got, err := io.ReadAll(c)
		if err != nil || string(got) != "hello\nping" {
			t.Errorf("%s: read %q, %v", addr, got, err)
		}
		if a := <-asked; a != "CONNECT "+want {
			t.Errorf("%s: asked the proxy for %q, want %q", addr, a, want)
		}
	}

	ip := lookup("198.18.0.1:53", "ssh.test")
	if other := lookup("8.8.8.8:53", "ssh.test"); other != ip { // a server of the program's choice
		t.Errorf("8.8.8.8 says %s, not %s", other, ip)
	}
	greeting(net.JoinHostPort(ip, "22"), "ssh.test:22")
	greeting("1.1.1.1:8443", "1.1.1.1:8443")

	// A refused destination is a failed connection, not an empty answer.
	c, err := d.Dial("tcp", net.JoinHostPort(lookup("198.18.0.1:53", "denied.test"), "443"))
	if err == nil {
		c.SetDeadline(time.Now().Add(5 * time.Second))
		_, err = io.ReadAll(c)
		c.Close()
	}
	if !errors.Is(err, unix.ECONNRESET) {
		t.Errorf("refused destination: %v, want a reset", err)
	}
	<-asked

	// What listens in the sandbox, on every address, keeps only its own.
	ln, err := net.Listen("tcp4", "0.0.0.0:8443")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	local, err := d.Dial("tcp", "127.0.0.1:8443")
	if err != nil {
		t.Fatalf("a local server: %v", err)
	}
	defer local.Close()
	in, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	in.Close()
	greeting("1.1.1.1:8443", "1.1.1.1:8443")

	// The rest fails at once: other UDP, ping, private addresses.
	if c, err := d.Dial("udp", "1.1.1.1:443"); !errors.Is(err, unix.ENETUNREACH) {
		t.Errorf("UDP to port 443: %v, %v", c, err)
	}
	if c, err := d.Dial("tcp", "10.1.2.3:80"); !errors.Is(err, unix.ENETUNREACH) {
		t.Errorf("a private address: %v, %v", c, err)
	}
	if n := len(asked); n != 0 {
		t.Errorf("the proxy was asked %d more times, first for %q", n, <-asked)
	}
}

func TestUseTransparentDNS(t *testing.T) {
	const ours = "nameserver 198.18.0.1\n"
	for _, tc := range []struct{ name, before, want string }{
		{"missing", "", ours},
		{"only comments", "# Intentionally empty: no nameserver here\n", ours},
		{"own server", "nameserver 1.1.1.1\n", "nameserver 1.1.1.1\n"},
	} {
		p := filepath.Join(t.TempDir(), "resolv.conf")
		if tc.before != "" {
			if err := os.WriteFile(p, []byte(tc.before), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if err := UseTransparentDNS(p); err != nil {
				t.Fatal(err)
			}
		}
		b, _ := os.ReadFile(p)
		if !strings.HasSuffix(string(b), tc.want) || strings.Count(string(b), "\nnameserver") > 1 {
			t.Errorf("%s: %q", tc.name, b)
		}
	}
}

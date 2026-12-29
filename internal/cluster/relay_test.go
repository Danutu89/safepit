package cluster

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

const relaySecret = "a-cluster-secret-of-enough-bytes-0123456789"

func identity(t *testing.T, secret, id string) *RelayIdentity {
	t.Helper()
	r, err := NewRelayIdentity(secret, id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// talk makes a connection and sends one byte each way: in TLS 1.3 a client
// learns only from the first read that its certificate was refused.
func talk(t *testing.T, server, client *tls.Config) (serverErr, clientErr error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	run := func(c *tls.Conn) error {
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.Write([]byte{1}); err != nil {
			return err
		}
		if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
			return err
		}
		if v := c.ConnectionState().Version; v != tls.VersionTLS13 {
			return fmt.Errorf("version %x", v)
		}
		return nil
	}
	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			err = run(tls.Server(c, server))
		}
		done <- err
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	clientErr = run(tls.Client(c, client))
	return <-done, clientErr
}

func TestRelayIdentity(t *testing.T) {
	a, b := identity(t, relaySecret, "ra"), identity(t, relaySecret, "rb")
	if se, ce := talk(t, a.ServerConfig(), b.ClientConfig("ra")); se != nil || ce != nil {
		t.Fatalf("two replicas of one cluster: server %v, client %v", se, ce)
	}

	other := identity(t, relaySecret+"x", "ra")
	// A certificate from somebody who knows the names but not the secret.
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: a.cert.Leaf.DNSNames, NotBefore: relayNotBefore,
		NotAfter: relayNotAfter, ExtKeyUsage: a.cert.Leaf.ExtKeyUsage}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	forged := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	with := func(c *tls.Config, change func(*tls.Config)) *tls.Config { change(c); return c }

	for name, c := range map[string]struct{ server, client *tls.Config }{
		"server with another secret": {other.ServerConfig(), b.ClientConfig("ra")},
		"client with another secret": {a.ServerConfig(), with(other.ClientConfig("ra"), func(c *tls.Config) { c.RootCAs = a.pool })},
		"another replica answers":    {a.ServerConfig(), b.ClientConfig("rc")},
		"replaced server certificate": {with(a.ServerConfig(), func(c *tls.Config) { c.Certificates = []tls.Certificate{forged} }),
			b.ClientConfig("ra")},
		"replaced client certificate": {a.ServerConfig(), with(b.ClientConfig("ra"), func(c *tls.Config) { c.Certificates = []tls.Certificate{forged} })},
		"client without certificate":  {a.ServerConfig(), with(b.ClientConfig("ra"), func(c *tls.Config) { c.Certificates = nil })},
		"TLS 1.2": {a.ServerConfig(), with(b.ClientConfig("ra"), func(c *tls.Config) {
			c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
		})},
	} {
		if se, ce := talk(t, c.server, c.client); se == nil || ce == nil {
			t.Errorf("%s: passed (server %v, client %v)", name, se, ce)
		}
	}
}

func TestRelayIdentityKeepsTheSecret(t *testing.T) {
	a, again := identity(t, relaySecret, "ra"), identity(t, relaySecret, "ra")
	if bytes.Contains(a.cert.Certificate[0], []byte(relaySecret)) {
		t.Error("the certificate holds the cluster secret")
	}
	if bytes.Equal(a.cert.PrivateKey.(ed25519.PrivateKey), again.cert.PrivateKey.(ed25519.PrivateKey)) {
		t.Error("two starts have the same key")
	}
	weak := strings.Repeat("s", MinRelaySecret-1)
	if _, err := NewRelayIdentity(weak, "ra"); err == nil || strings.Contains(err.Error(), weak) {
		t.Errorf("a short secret: %v", err)
	}
}

func TestCheckRelayHostPort(t *testing.T) {
	for _, ok := range []string{"10.0.0.1:7443", "[fd00::1]:7443", "gw-1.internal:1", "gw_1:65535", "localhost:7443", "gw.:80"} {
		if err := CheckRelayHostPort(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", ":7443", "0.0.0.0:7443", "[::]:7443", "224.0.0.1:1", "[fe80::1%en0]:1", "10.0.0.1", "10.0.0.1:0",
		"10.0.0.1:65536", "10.0.0.1:+1", "10.0.0.1:07", "10.0.0:1", "a b:1", "a/b:1", "user@host:1", "-a:1", "a..b:1", "https://a:1", ".:1"} {
		if CheckRelayHostPort(bad) == nil {
			t.Errorf("%q passed", bad)
		}
	}
}

// FuzzParseRelayAddr: an address from the database is either the path of a Unix
// socket or a network address that is safe to dial, and never one for the other.
func FuzzParseRelayAddr(f *testing.F) {
	for _, s := range []string{"", "/data/replicas/r1.sock", "tls://10.0.0.1:7443", "tls://[fd00::1]:7443", "tls://gw-1:7443", "tls://",
		"tls://0.0.0.0:1", "tls://a:0", "tls:///data/r1.sock", "TLS://a:1", "tls://a@b:1", "tls://[::ffff:0.0.0.0]:1", "tls://tls://a:1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, addr string) {
		hp, network, err := ParseRelayAddr(addr)
		if network != strings.HasPrefix(addr, "tls://") {
			t.Fatalf("%q: network = %v", addr, network)
		}
		if !network || err != nil {
			if hp != "" || (!network && err != nil) {
				t.Fatalf("%q: %q %v", addr, hp, err)
			}
			return
		}
		if RelayAddr(hp) != addr {
			t.Fatalf("%q came back as %q", addr, hp)
		}
		host, port, err := net.SplitHostPort(hp)
		if err != nil || host == "" || port == "0" || strings.ContainsAny(host, "/@% \r\n") {
			t.Fatalf("%q: host %q port %q %v", addr, host, port, err)
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
			t.Fatalf("%q is a wildcard", addr)
		}
	})
}

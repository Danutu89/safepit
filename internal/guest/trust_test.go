package guest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testCA(t *testing.T, id string, isCA bool) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), BasicConstraintsValid: true, IsCA: isCA,
		Subject:   pkix.Name{CommonName: "Safepit egress  CA " + id, Organization: []string{"safepit"}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// debianRoot is a root with Debian's trust store layout and one public CA.
func debianRoot(t *testing.T, public []byte) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"etc/ssl/certs", "usr/local/share/ca-certificates"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "etc/ssl/certs/ca-certificates.crt"), public, 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func trustGuest(t *testing.T, root string, system bool) *Client {
	t.Helper()
	s, err := New(Config{Root: root, StateDir: t.TempDir(), SystemTrust: system})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.ControlHandler())
	t.Cleanup(func() { s.Close(); ts.Close() })
	return &Client{Base: ts.URL, HTTP: ts.Client()}
}

func TestSetCAUpdatesSystemTrust(t *testing.T) {
	public, ca1, ca2 := testCA(t, "public", true), testCA(t, "sb1", true), testCA(t, "sb1", true)
	root := debianRoot(t, public)
	c := trustGuest(t, root, true)
	ctx := context.Background()
	bundle := filepath.Join(root, "etc/ssl/certs/ca-certificates.crt")
	// Installing twice changes nothing; ca2 (a fork's own CA) replaces ca1.
	for _, ca := range [][]byte{ca1, ca1, ca2} {
		if err := c.SetCA(ctx, ca); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(bundle)
		if want := string(public) + string(ca); string(b) != want {
			t.Fatalf("bundle has %d certificates, want the public CA and the sandbox CA", bytes.Count(b, []byte("BEGIN CERT")))
		}
		for _, p := range []string{"etc/safepit/ca.pem", "etc/ssl/certs/safepit-egress.pem", "usr/local/share/ca-certificates/safepit-egress.crt"} {
			if b, _ := os.ReadFile(filepath.Join(root, p)); !bytes.Equal(b, ca) {
				t.Errorf("%s does not hold the current CA", p)
			}
		}
	}
	links, _ := filepath.Glob(filepath.Join(root, "etc/ssl/certs/*.0"))
	if len(links) != 1 {
		t.Fatalf("hash links = %v, want one", links)
	}
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("no openssl to check the hash link with")
	}
	out, err := exec.Command(openssl, "x509", "-hash", "-noout", "-in", links[0]).Output()
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimSpace(string(out)) + ".0"; filepath.Base(links[0]) != want {
		t.Errorf("hash link %s, openssl wants %s", filepath.Base(links[0]), want)
	}
}

// Chrome on Linux ignores the system store; a policy tells it.
func TestSetCAUpdatesChromePolicy(t *testing.T) {
	ca1, ca2 := testCA(t, "sb1", true), testCA(t, "sb1", true)
	root := debianRoot(t, testCA(t, "public", true))
	dir := filepath.Join(root, "etc/opt/chrome/policies/managed")
	c := trustGuest(t, root, true)
	if err := c.SetCA(t.Context(), ca1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/opt")); !os.IsNotExist(err) {
		t.Fatalf("a policy was made for a Chrome that isn't there: %v", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, ca := range [][]byte{ca1, ca2} {
		if err := c.SetCA(t.Context(), ca); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "safepit-egress.json"))
		if err != nil {
			t.Fatal(err)
		}
		var policy struct{ CACertificates [][]byte }
		if err := json.Unmarshal(b, &policy); err != nil {
			t.Fatal(err)
		}
		block, _ := pem.Decode(ca)
		if len(policy.CACertificates) != 1 || !bytes.Equal(policy.CACertificates[0], block.Bytes) {
			t.Fatalf("the policy doesn't hold exactly the current CA: %s", b)
		}
	}
}

func TestSetCALocalDevTouchesOnlyTheFile(t *testing.T) {
	public, ca := testCA(t, "public", true), testCA(t, "sb1", true)
	root := debianRoot(t, public)
	if err := trustGuest(t, root, false).SetCA(context.Background(), ca); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "etc/safepit/ca.pem")); !bytes.Equal(b, ca) {
		t.Error("ca.pem was not written")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "etc/ssl/certs/ca-certificates.crt")); !bytes.Equal(b, public) {
		t.Error("the system bundle changed in local dev")
	}
}

func TestSetCARejectsOtherInput(t *testing.T) {
	c := trustGuest(t, t.TempDir(), true)
	two := append(testCA(t, "a", true), testCA(t, "b", true)...)
	for name, in := range map[string][]byte{"garbage": []byte("x"), "leaf": testCA(t, "l", false), "two": two} {
		if err := c.SetCA(context.Background(), in); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// An image without a trust store still gets the file.
	if err := c.SetCA(context.Background(), testCA(t, "a", true)); err != nil {
		t.Error(fmt.Errorf("image without a trust store: %w", err))
	}
}

package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// createAndExec creates a sandbox through base and runs a command in it.
func createAndExec(t *testing.T, hc *http.Client, base, key, word string) {
	t.Helper()
	call := func(path, body string) (int, []byte) {
		req, err := http.NewRequest("POST", base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, b
	}
	code, b := call("/v1/sandboxes", `{}`)
	var sb proto.Sandbox
	if code != http.StatusCreated || json.Unmarshal(b, &sb) != nil {
		t.Fatalf("create: %d %s", code, b)
	}
	code, b = call("/v1/sandboxes/"+sb.ID+"/exec", `{"cmd":["echo","`+word+`"]}`)
	if code != http.StatusOK || !bytes.Contains(b, []byte(word)) {
		t.Fatalf("exec: %d %s", code, b)
	}
}

// startAll starts role all with the local runtime.
func startAll(t *testing.T, cfg Config) *App {
	t.Helper()
	cfg.Role, cfg.Runtime = "all", "local"
	// Not t.TempDir: the relay socket's path must stay under 104 bytes.
	dir, err := os.MkdirTemp("", "sp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	cfg.DataDir = dir
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

// trusting returns a client that verifies the server as host against pool and
// opens a new connection for every request.
func trusting(pool *x509.CertPool, host string) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{RootCAs: pool, ServerName: host},
	}}
}

// The in-process node must work with a certificate that is not valid for the
// loopback address and that nothing on this machine trusts, also after the
// certificate is replaced.
func TestRoleAllServesTLSFiles(t *testing.T) {
	const host = "safepit.example.com"
	for _, ha := range []bool{false, true} {
		name := "single"
		if ha {
			name = "ha and reuse-port"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			certFile, keyFile, pool := selfSignedCert(t, dir, "api", 1, host)
			a := startAll(t, Config{
				TLS: TLSModeFiles, TLSCert: certFile, TLSKey: keyFile,
				Domain: "example.com", Listen: "127.0.0.1:0",
				Store: map[bool]string{true: "sqlite"}[ha], HA: ha, ReusePort: ha, HeartbeatInterval: 20 * time.Millisecond,
			})
			if !strings.HasPrefix(a.URL, "https://127.0.0.1:") {
				t.Fatalf("url = %q", a.URL)
			}
			createAndExec(t, trusting(pool, host), a.URL, a.APIKey, "first")

			// Replace the certificate: clients see the new one, the node goes on.
			newCert, newKey, pool2 := selfSignedCert(t, dir, "next", 2, host)
			later := time.Now().Add(2 * time.Second)
			for from, to := range map[string]string{newCert: certFile, newKey: keyFile} {
				b, err := os.ReadFile(from)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(to, b, 0o600); err != nil {
					t.Fatal(err)
				}
				os.Chtimes(to, later, later)
			}
			createAndExec(t, trusting(pool2, host), a.URL, a.APIKey, "second")
		})
	}
}

// In acme mode the node must work before any certificate exists, and starting
// must not ask for one.
func TestRoleAllStartsWithoutACMECertificate(t *testing.T) {
	var asked atomic.Int32
	ca := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Error(w, "no certificates here", http.StatusServiceUnavailable)
	}))
	defer ca.Close()
	defer func(tlsAddr, httpAddr string) { acmeTLSAddr, acmeHTTPAddr = tlsAddr, httpAddr }(acmeTLSAddr, acmeHTTPAddr)
	acmeTLSAddr, acmeHTTPAddr = "127.0.0.1:0", "127.0.0.1:0"

	a := startAll(t, Config{TLS: TLSModeACME, Domain: "example.com", ACMEDirectory: ca.URL})
	if a.URL != "https://safepit.example.com" {
		t.Fatalf("url = %q", a.URL)
	}
	// No client can get past the handshake yet; ask the gateway itself.
	api := httptest.NewServer(a.Gateway.Handler())
	defer api.Close()
	createAndExec(t, api.Client(), api.URL, a.APIKey, "no-certificate")
	if n := asked.Load(); n != 0 {
		t.Fatalf("the ACME server was contacted %d times", n)
	}
}

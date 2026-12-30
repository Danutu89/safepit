package app

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestResolveTLSMode(t *testing.T) {
	tests := []struct {
		name      string
		mode      string
		cert, key string
		domain    string
		listenSet bool
		publicSet bool
		want      string
		wantErr   bool
	}{
		{name: "auto default dev off", mode: "auto", domain: "localhost", want: "off"},
		{name: "auto real domain no explicit flags", mode: "auto", domain: "example.com", want: "acme"},
		{name: "auto explicit listen keeps proxy install", mode: "auto", domain: "example.com", listenSet: true, want: "off"},
		{name: "auto explicit public url keeps proxy install", mode: "auto", domain: "example.com", publicSet: true, want: "off"},
		{name: "auto both explicit", mode: "auto", domain: "example.com", listenSet: true, publicSet: true, want: "off"},
		{name: "auto files wins", mode: "auto", cert: "/c", key: "/k", domain: "example.com", listenSet: true, want: "files"},
		{name: "auto half files still files then error", mode: "auto", cert: "/c", domain: "example.com", wantErr: true},
		{name: "auto .localhost not real", mode: "auto", domain: "app.localhost", want: "off"},
		{name: "auto .local not real", mode: "auto", domain: "safepit-test.local", want: "off"},
		{name: "auto IP not real", mode: "auto", domain: "127.0.0.1", want: "off"},
		{name: "auto empty domain off", mode: "auto", domain: "", want: "off"},
		{name: "explicit off", mode: "off", domain: "example.com", want: "off"},
		{name: "explicit files", mode: "files", cert: "/c", key: "/k", domain: "localhost", want: "files"},
		{name: "explicit files missing key", mode: "files", cert: "/c", wantErr: true},
		{name: "explicit acme real domain", mode: "acme", domain: "example.com", want: "acme"},
		{name: "explicit acme localhost rejected", mode: "acme", domain: "localhost", wantErr: true},
		{name: "empty mode is auto", mode: "", domain: "example.com", want: "acme"},
		{name: "unknown mode", mode: "bogus", domain: "example.com", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveTLSMode(tc.mode, tc.cert, tc.key, tc.domain, tc.listenSet, tc.publicSet)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got mode %q", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("mode = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestACMEHostPolicy(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	if err := st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	mk := func(id, state, previewAuth string) {
		t.Helper()
		if err := st.CreateSandbox(ctx, store.Sandbox{
			ID: id, OwnerID: "o1", TemplateID: "base", NodeID: "n1", Runtime: "local",
			State: state, PreviewAuth: previewAuth, CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	mk("tokrun", proto.StateRunning, "token")
	mk("pubrun", proto.StateRunning, "public")
	mk("tokerr", proto.StateError, "token")
	mk("tokdel", proto.StateRunning, "token")
	st.DeleteSandbox(ctx, "tokdel")

	off := acmeHostPolicy(st, "example.com", "safepit.example.com", false)
	if err := off(ctx, "safepit.example.com"); err != nil {
		t.Fatalf("API host refused: %v", err)
	}
	if err := off(ctx, "SAFEPIT.Example.COM:443"); err != nil {
		t.Fatalf("API host with port/case refused: %v", err)
	}
	if err := off(ctx, "3000-tokrun.safepit.example.com"); err == nil {
		t.Fatal("preview host allowed while --tls-preview-acme is off")
	}
	if err := off(ctx, "evil.example.net"); err == nil {
		t.Fatal("unknown host allowed")
	}

	on := acmeHostPolicy(st, "example.com", "safepit.example.com", true)
	if err := on(ctx, "safepit.example.com"); err != nil {
		t.Fatalf("API host refused: %v", err)
	}
	if err := on(ctx, "3000-tokrun.safepit.example.com"); err != nil {
		t.Fatalf("live token sandbox preview refused: %v", err)
	}
	for _, host := range []string{
		"3000-pubrun.safepit.example.com", // public preview: id is the secret
		"3000-tokerr.safepit.example.com", // not live
		"3000-tokdel.safepit.example.com", // deleted sandbox
		"3000-missing.safepit.example.com",
		"3000-tokrun.safepit.evil.com",
	} {
		if err := on(ctx, host); err == nil {
			t.Fatalf("host %q allowed by preview ACME policy", host)
		}
	}
}

func TestHTTPSRedirectHandler(t *testing.T) {
	h := httpsRedirectHandler()
	for _, tc := range []struct {
		host, uri, want string
	}{
		{"safepit.example.com", "/a/b?x=1", "https://safepit.example.com/a/b?x=1"},
		{"safepit.example.com:80", "/", "https://safepit.example.com/"},
		{"safepit.example.com:8080", "/p", "https://safepit.example.com:8080/p"},
	} {
		req := httptest.NewRequest("GET", "http://"+tc.host+tc.uri, nil)
		req.Host = tc.host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMovedPermanently {
			t.Fatalf("%s%s: status %d", tc.host, tc.uri, rec.Code)
		}
		if got := rec.Header().Get("Location"); got != tc.want {
			t.Fatalf("%s%s: Location = %q, want %q", tc.host, tc.uri, got, tc.want)
		}
	}
}

// selfSignedCert writes a self-signed PEM cert/key pair for localhost and
// 127.0.0.1 (or only for hosts, when given) and returns their paths and a pool
// trusting it.
func selfSignedCert(t testing.TB, dir, name string, serial int64, hosts ...string) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	if len(hosts) > 0 {
		tmpl.Subject.CommonName, tmpl.DNSNames, tmpl.IPAddresses = hosts[0], hosts, nil
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	certFile = filepath.Join(dir, name+".crt")
	keyFile = filepath.Join(dir, name+".key")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("failed to trust test cert")
	}
	return certFile, keyFile, pool
}

func certSerial(t *testing.T, cert *tls.Certificate) int64 {
	t.Helper()
	if cert == nil || len(cert.Certificate) == 0 {
		t.Fatal("nil certificate")
	}
	parsed, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return parsed.SerialNumber.Int64()
}

func TestCertReloaderHotReloadAndKeepOld(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, _ := selfSignedCert(t, dir, "api", 1)
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	r, err := newCertReloader(certFile, keyFile, lg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.GetCertificate(&tls.ClientHelloInfo{ServerName: "localhost"})
	if err != nil || certSerial(t, got) != 1 {
		t.Fatalf("initial cert serial = %v, err=%v", got, err)
	}

	// A broken pair keeps the old certificate.
	if err := os.WriteFile(certFile, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Second)
	os.Chtimes(certFile, later, later)
	got, err = r.GetCertificate(&tls.ClientHelloInfo{ServerName: "localhost"})
	if err != nil || certSerial(t, got) != 1 {
		t.Fatalf("after invalid cert: serial=%v err=%v (want old serial 1)", got, err)
	}

	// A valid new pair is loaded.
	cert2, key2, _ := selfSignedCert(t, dir, "new", 2)
	certPEM, _ := os.ReadFile(cert2)
	keyPEM, _ := os.ReadFile(key2)
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(certFile, later.Add(time.Second), later.Add(time.Second))
	os.Chtimes(keyFile, later.Add(time.Second), later.Add(time.Second))
	got, err = r.GetCertificate(&tls.ClientHelloInfo{ServerName: "localhost"})
	if err != nil || certSerial(t, got) != 2 {
		t.Fatalf("after reload: serial=%v err=%v (want 2)", got, err)
	}
}

func TestTLSBundleFilesPreviewSelection(t *testing.T) {
	dir := t.TempDir()
	apiC, apiK, _ := selfSignedCert(t, dir, "api", 11)
	prevC, prevK, _ := selfSignedCert(t, dir, "preview", 22)
	cfg := &Config{TLS: TLSModeFiles, TLSCert: apiC, TLSKey: apiK, TLSPreviewCert: prevC, TLSPreviewKey: prevK, Domain: "example.com", DataDir: dir}
	b, err := buildTLSBundle(cfg, store.NewMemory(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if b.config.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x, want TLS 1.2", b.config.MinVersion)
	}
	got, err := b.config.GetCertificate(&tls.ClientHelloInfo{ServerName: "safepit.example.com"})
	if err != nil || certSerial(t, got) != 11 {
		t.Fatalf("api host cert serial = %v, err=%v (want 11)", got, err)
	}
	got, err = b.config.GetCertificate(&tls.ClientHelloInfo{ServerName: "3000-sb123.safepit.example.com"})
	if err != nil || certSerial(t, got) != 22 {
		t.Fatalf("preview host cert serial = %v, err=%v (want 22)", got, err)
	}
}

func TestACMEBundleCacheDirAndNoNetwork(t *testing.T) {
	dir := t.TempDir()
	var logs bytes.Buffer
	lg := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	cfg := &Config{
		TLS: TLSModeACME, Domain: "example.com", DataDir: dir,
		ACMEDirectory: "https://acme-staging-v02.api.letsencrypt.org/directory",
	}
	b, err := buildTLSBundle(cfg, store.NewMemory(), lg)
	if err != nil {
		t.Fatal(err)
	}
	if b.publicURL != "https://safepit.example.com" || b.apiHost != "safepit.example.com" {
		t.Fatalf("acme public url/host = %q / %q", b.publicURL, b.apiHost)
	}
	if b.httpHandler == nil {
		t.Fatal("acme mode has no :80 handler")
	}
	fi, err := os.Stat(filepath.Join(dir, "acme"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("acme cache mode = %v, want 0700", fi.Mode().Perm())
	}
	if !bytes.Contains(logs.Bytes(), []byte("preview certificate")) {
		t.Fatalf("expected startup warning about missing preview certificate, got %q", logs.String())
	}
	if b.config.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x", b.config.MinVersion)
	}
	foundALPN := false
	for _, p := range b.config.NextProtos {
		if p == "h2" {
			t.Fatal("h2 must not be offered: Upgrade (WebSocket/tunnel) needs HTTP/1.1")
		}
		if p == "acme-tls/1" {
			foundALPN = true
		}
	}
	if !foundALPN {
		t.Fatalf("NextProtos = %v, missing acme-tls/1", b.config.NextProtos)
	}
}

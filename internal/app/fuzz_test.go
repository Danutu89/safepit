package app

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// FuzzTLSMode: the mode is always one the server knows, never less safe than
// what was asked for, and an ACME setup that is accepted can get a certificate
// for its own API host.
func FuzzTLSMode(f *testing.F) {
	f.Add("auto", "", "", "example.com", false, false)
	f.Add("auto", "/c", "", "example.com", false, false)
	f.Add("", "/c", "/k", "localhost", true, true)
	f.Add("acme", "", "", "example.com.", true, true)
	f.Add("acme", "", "", " Example.com ", false, false)
	f.Add("ACME", "", "", "example.com", false, false)
	f.Add("off", "/c", "/k", "example.com", false, false)
	f.Fuzz(func(t *testing.T, mode, cert, key, domain string, listenSet, publicSet bool) {
		got, err := ResolveTLSMode(mode, cert, key, domain, listenSet, publicSet)
		if err != nil {
			if got != "" {
				t.Fatalf("mode %q with error %v", got, err)
			}
			return
		}
		auto := mode == "" || mode == TLSModeAuto
		if !auto && got != mode {
			t.Fatalf("asked for %q, got %q", mode, got)
		}
		switch got {
		case TLSModeFiles:
			if cert == "" || key == "" {
				t.Fatal("files without both files")
			}
		case TLSModeACME:
			if auto && (listenSet || publicSet || cert != "" || key != "") {
				t.Fatal("auto chose acme over explicit settings")
			}
			if net.ParseIP(domain) != nil || !strings.Contains(domain, ".") {
				t.Fatalf("acme for %q", domain)
			}
			host, public := acmePublicURL("", domain)
			policy := acmeHostPolicy(store.NewMemory(), domain, host, false)
			if err := policy(context.Background(), host); err != nil {
				t.Fatalf("domain %q: no certificate for its own API host: %v", domain, err)
			}
			if public != "https://"+host {
				t.Fatalf("public URL %q for host %q", public, host)
			}
		case TLSModeOff:
			if auto && (cert != "" || key != "") {
				t.Fatal("auto turned TLS off although a file was given")
			}
		default:
			t.Fatalf("mode %q", got)
		}
	})
}

// previewName matches what the preview certificate and its policy are for. It
// is written apart from the code under test.
var previewName = regexp.MustCompile(`^[1-9][0-9]{0,4}-([^.]+)\.safepit\.example\.com$`)

// FuzzACMEPolicy: a certificate is requested only for the API host or for the
// preview host of a live sandbox that needs a token.
func FuzzACMEPolicy(f *testing.F) {
	st := store.NewMemory()
	if err := st.UpsertTemplate(context.Background(), store.Template{ID: "base", Name: "base"}); err != nil {
		f.Fatal(err)
	}
	for id, s := range map[string][2]string{
		"tokrun":  {proto.StateRunning, "token"},
		"pubrun":  {proto.StateRunning, "public"},
		"tokerr":  {proto.StateError, "token"},
		"toklost": {proto.StateLost, "token"},
	} {
		if err := st.CreateSandbox(context.Background(), store.Sandbox{
			ID: id, OwnerID: "o1", TemplateID: "base", NodeID: "n1", Runtime: "local",
			State: s[0], PreviewAuth: s[1], CreatedAt: time.Now().UTC(),
		}); err != nil {
			f.Fatal(err)
		}
		f.Add("3000-"+id+".safepit.example.com", true)
	}
	f.Add("safepit.example.com", false)
	f.Add("SAFEPIT.example.com.:443", false)
	f.Add("3000-tokrun.safepit.example.com", false)
	f.Add("03000-tokrun.safepit.example.com", true)
	f.Add("+3000-tokrun.safepit.example.com", true)
	f.Add("x.3000-tokrun.safepit.example.com", true)
	f.Add("3000-tokrun.safepit.example.com.evil.com", true)
	f.Add("[safepit.example.com]:443", true)
	f.Fuzz(func(t *testing.T, host string, preview bool) {
		err := acmeHostPolicy(st, "Example.com", "Safepit.example.com", preview)(context.Background(), host)
		if err != nil {
			return
		}
		h := normalizeTLSHost(host)
		if hp, _, err := net.SplitHostPort(h); err == nil {
			h = hp
		}
		if h == "safepit.example.com" {
			return
		}
		if m := previewName.FindStringSubmatch(h); !preview || m == nil || m[1] != "tokrun" {
			t.Fatalf("a certificate for %q (previews: %v)", host, preview)
		}
	})
}

// FuzzSNI: the preview certificate goes to preview names only, every other
// name gets the API certificate, and nothing makes the choice fail.
func FuzzSNI(f *testing.F) {
	dir := f.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	load := func(name string, serial int64) *certReloader {
		cert, key, _ := selfSignedCert(f, dir, name, serial)
		r, err := newCertReloader(cert, key, log)
		if err != nil {
			f.Fatal(err)
		}
		return r
	}
	api, preview := load("api", 1), load("preview", 2)
	f.Add("safepit.example.com", "http/1.1", false)
	f.Add("3000-a.safepit.example.com", "http/1.1", false)
	f.Add("3000-A.SAFEPIT.example.com.", "", false)
	f.Add("3000-a.safepit.example.com", acme.ALPNProto, false)
	f.Add("3000-a.safepit.example.com", acme.ALPNProto, true)
	f.Add("", "", true)
	f.Add("a.b.safepit.example.com", "", true)
	f.Add("99999-a.safepit.example.com", "", true)
	f.Fuzz(func(t *testing.T, name, alpn string, second bool) {
		hello := &tls.ClientHelloInfo{ServerName: name, SupportedProtos: []string{alpn}}
		if second {
			hello.SupportedProtos = append(hello.SupportedProtos, "http/1.1")
		}
		m := previewName.FindStringSubmatch(normalizeTLSHost(name))
		isPreview := m != nil
		if isPreview {
			port, _, _ := strings.Cut(normalizeTLSHost(name), "-")
			isPreview = len(port) < 5 || port <= "65535"
		}

		files := &tlsCertSource{api: api, preview: preview, domain: "example.com"}
		cert, err := files.getCertificate(hello)
		if err != nil {
			t.Fatalf("no certificate for %q: %v", name, err)
		}
		want := int64(1)
		if isPreview {
			want = 2
		}
		if got := cert.Leaf.SerialNumber.Int64(); got != want {
			t.Fatalf("certificate %d for %q, want %d", got, name, want)
		}

		// With ACME the manager is asked for everything but previews. This one
		// refuses every host, so nothing leaves the test.
		refuse := errors.New("refused by the test")
		with := &tlsCertSource{preview: preview, domain: "example.com", acme: &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: func(context.Context, string) error { return refuse },
		}}
		challenge := !second && alpn == acme.ALPNProto
		cert, err = with.getCertificate(hello)
		if isPreview && !challenge {
			if err != nil || cert.Leaf.SerialNumber.Int64() != 2 {
				t.Fatalf("acme: %q did not get the preview certificate: %v", name, err)
			}
		} else if err == nil {
			t.Fatalf("acme: %q got a certificate the policy refuses", name)
		}
	})
}

// FuzzHTTPSRedirect: whatever the request line and the Host header are, the
// redirect stays on the host that was asked for.
func FuzzHTTPSRedirect(f *testing.F) {
	for _, s := range [][2]string{
		{"/a/b?x=1", "safepit.example.com"},
		{"//evil.com/x", "safepit.example.com:80"},
		{"http://safepit.example.com/x", "other"},
		{"x:.evil.com/", "safepit.example.com"},
		{"x:@evil.com/", "safepit.example.com"},
		{"*", "safepit.example.com"},
		{"/", "[::1]:80"},
		{"/", "[::1]"},
		{"/", "safepit.example.com:"},
		{"/", ""},
		{"/", "a@evil.com"},
		{`/\evil.com`, "safepit.example.com:8080"},
	} {
		f.Add(s[0], s[1])
	}
	h := httpsRedirectHandler()
	f.Fuzz(func(t *testing.T, target, host string) {
		req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(
			"GET " + target + " HTTP/1.1\r\nHost: " + host + "\r\n\r\n")))
		if err != nil {
			t.Skip()
		}
		// The server refuses these before any handler.
		if strings.ContainsFunc(req.Host, func(r rune) bool { return r <= ' ' || r >= 0x7f || strings.ContainsRune("\"/<>?\\^`{|}#", r) }) {
			t.Skip()
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusBadRequest {
			return
		}
		loc := rec.Header().Get("Location")
		u, err := url.Parse(loc)
		if rec.Code != http.StatusMovedPermanently || err != nil {
			t.Fatalf("%q on %q: %d %q %v", target, host, rec.Code, loc, err)
		}
		asked, err := url.Parse("https://" + req.Host)
		if err != nil {
			t.Fatalf("%q on %q: redirected a host that does not parse to %q", target, host, loc)
		}
		if u.Scheme != "https" || u.User != nil || u.Host == "" || u.Hostname() != asked.Hostname() || u.Port() == "80" {
			t.Fatalf("%q on %q goes to %q", target, host, loc)
		}
		if u.Path != "" && u.Path[0] != '/' {
			t.Fatalf("%q on %q goes to %q", target, host, loc)
		}
	})
}

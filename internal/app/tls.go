package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// TLS modes of the gateway listener.
const (
	TLSModeAuto  = "auto"
	TLSModeACME  = "acme"
	TLSModeFiles = "files"
	TLSModeOff   = "off"
)

// isRealDomain reports whether d looks like a public DNS domain that can get
// an ACME certificate (not localhost, not a .localhost/.local/.internal name,
// not an IP address, at least two labels of letters, digits and hyphens).
func isRealDomain(d string) bool {
	d = normalizeTLSHost(d)
	if d == "" || d == "localhost" || net.ParseIP(d) != nil {
		return false
	}
	for _, suf := range []string{".localhost", ".local", ".internal"} {
		if strings.HasSuffix(d, suf) {
			return false
		}
	}
	labels := strings.Split(d, ".")
	for _, l := range labels {
		if l == "" || strings.Trim(l, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return false
		}
	}
	return len(labels) > 1
}

// ResolveTLSMode applies the --tls=auto rules and validates the explicit
// modes. auto = files when --tls-cert/--tls-key are set; else acme when
// --domain is a real domain and neither --listen nor --public-url was given
// explicitly; else off.
func ResolveTLSMode(mode, cert, key, domain string, listenSet, publicURLSet bool) (string, error) {
	if mode == "" {
		mode = TLSModeAuto
	}
	switch mode {
	case TLSModeOff, TLSModeFiles, TLSModeACME:
	case TLSModeAuto:
		switch {
		case cert != "" || key != "":
			mode = TLSModeFiles
		case isRealDomain(domain) && !listenSet && !publicURLSet:
			mode = TLSModeACME
		default:
			mode = TLSModeOff
		}
	default:
		return "", fmt.Errorf("tls: unknown mode %q (want auto, acme, files or off)", mode)
	}
	switch mode {
	case TLSModeFiles:
		if cert == "" || key == "" {
			return "", errors.New("tls=files requires both --tls-cert and --tls-key")
		}
	case TLSModeACME:
		if !isRealDomain(domain) {
			return "", fmt.Errorf("tls=acme requires a real --domain (got %q)", domain)
		}
	}
	return mode, nil
}

// acmePublicURL derives the API host and the https public URL for acme mode:
// the host of --public-url when set, else safepit.<domain>.
func acmePublicURL(publicURL, domain string) (apiHost, out string) {
	if publicURL != "" {
		if u, err := url.Parse(publicURL); err == nil && u.Host != "" {
			return normalizeTLSHost(u.Hostname()), "https://" + u.Host
		}
	}
	h := "safepit." + normalizeTLSHost(domain)
	return h, "https://" + h
}

// fileStamp identifies a file version cheaply (mtime + size).
type fileStamp struct {
	mod  time.Time
	size int64
	ok   bool
}

func stampOf(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{mod: fi.ModTime(), size: fi.Size(), ok: true}, nil
}

// certReloader serves a PEM certificate/key pair from disk and reloads it
// when either file changes, keeping the last valid certificate if the new
// pair is invalid.
type certReloader struct {
	certFile, keyFile string
	log               *slog.Logger

	mu        sync.Mutex
	cert      *tls.Certificate
	certStamp fileStamp
	keyStamp  fileStamp
	lastErr   string
}

func newCertReloader(certFile, keyFile string, log *slog.Logger) (*certReloader, error) {
	if log == nil {
		log = slog.Default()
	}
	r := &certReloader{certFile: certFile, keyFile: keyFile, log: log}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("tls: load %s / %s: %w", certFile, keyFile, err)
	}
	cs, err := stampOf(certFile)
	if err != nil {
		return nil, err
	}
	ks, err := stampOf(keyFile)
	if err != nil {
		return nil, err
	}
	r.cert, r.certStamp, r.keyStamp = &cert, cs, ks
	return r, nil
}

// GetCertificate implements tls.Config.GetCertificate.
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cs, cerr := stampOf(r.certFile)
	ks, kerr := stampOf(r.keyFile)
	if cerr == nil && kerr == nil && cs == r.certStamp && ks == r.keyStamp {
		return r.cert, nil
	}
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		// Keep serving the old certificate. Retry on a later handshake.
		if msg := err.Error(); msg != r.lastErr {
			r.lastErr = msg
			r.log.Warn("tls: certificate reload failed, keeping the previous certificate", "cert", r.certFile, "err", err)
		}
		return r.cert, nil
	}
	r.lastErr = ""
	r.cert = &cert
	if cerr == nil {
		r.certStamp = cs
	}
	if kerr == nil {
		r.keyStamp = ks
	}
	return r.cert, nil
}

// tlsCertSource picks the certificate per SNI host: the wildcard preview
// certificate for <port>-<id>.safepit.<domain> when configured, the ACME manager
// (or the API files certificate) otherwise.
type tlsCertSource struct {
	api     *certReloader
	preview *certReloader
	acme    *autocert.Manager
	domain  string
}

func normalizeTLSHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	return strings.TrimSuffix(h, ".")
}

func (s *tlsCertSource) getCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	// ACME tls-alpn-01 challenge handshakes always go to the manager.
	if s.acme != nil && len(hello.SupportedProtos) == 1 && hello.SupportedProtos[0] == acme.ALPNProto {
		return s.acme.GetCertificate(hello)
	}
	host := normalizeTLSHost(hello.ServerName)
	if s.preview != nil {
		if _, _, ok := gateway.ParsePreviewHost(host, s.domain); ok {
			return s.preview.GetCertificate(hello)
		}
	}
	if s.acme != nil {
		return s.acme.GetCertificate(hello)
	}
	if s.api != nil {
		return s.api.GetCertificate(hello)
	}
	return nil, errors.New("tls: no certificate configured")
}

// acmeHostPolicy allows ACME certificates for the API host and, only when
// previewACME is enabled, for preview hosts of live sandboxes whose previews
// require a token (a per-host certificate publishes the sandbox id in
// Certificate Transparency logs, and that id is the secret of public previews).
func acmeHostPolicy(st store.Store, domain, apiHost string, previewACME bool) autocert.HostPolicy {
	domain = normalizeTLSHost(domain)
	apiHost = normalizeTLSHost(apiHost)
	return func(ctx context.Context, host string) error {
		h := normalizeTLSHost(host)
		if hp, _, err := net.SplitHostPort(h); err == nil {
			h = hp
		}
		if h == apiHost {
			return nil
		}
		if previewACME {
			if _, id, ok := gateway.ParsePreviewHost(h, domain); ok {
				sb, err := st.GetSandbox(ctx, id)
				if err != nil {
					return fmt.Errorf("acme: unknown host %q", host)
				}
				live := sb.State == proto.StateCreating || sb.State == proto.StateRunning || sb.State == proto.StatePaused || sb.State == proto.StateHibernated
				if !live || sb.PreviewAuth != "token" {
					return fmt.Errorf("acme: preview certificates are only for live sandboxes with preview_auth token")
				}
				return nil
			}
		}
		return fmt.Errorf("acme: host %q is not allowed", host)
	}
}

// httpsRedirectHandler sends plain HTTP requests (other than ACME HTTP-01
// challenges, which autocert intercepts before the fallback) to https.
func httpsRedirectHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, uri := r.Host, r.URL.RequestURI()
		// Without a path of its own ("GET x:.evil.com/") or with a user in the
		// host, the target would be another host than the one asked for.
		u, err := url.Parse("https://" + host)
		if err != nil || u.Hostname() == "" || u.Host != host || !strings.HasPrefix(uri, "/") ||
			strings.Contains(u.Hostname(), ":") && host[0] != '[' {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if h, port, err := net.SplitHostPort(host); err == nil && port == "80" {
			host = h
			if strings.Contains(h, ":") {
				host = "[" + h + "]" // IPv6
			}
		}
		http.Redirect(w, r, "https://"+host+uri, http.StatusMovedPermanently)
	})
}

// previewHTTP2 returns cfg with HTTP/2 offered to preview hosts, and to nobody
// else. A page of a dev server loads hundreds of modules, and over HTTP/1.1 a
// browser asks for six at a time. WebSockets go on working: HTTP/2 can't carry
// one here and says so, and browsers open a connection for it that offers
// HTTP/1.1 alone. The API with the tunnels of the nodes stays on HTTP/1.1.
func previewHTTP2(cfg *tls.Config, domain string) *tls.Config {
	h1, h2 := cfg.Clone(), cfg.Clone()
	// The config of the server has to be the one with h2: http.Server.Serve looks
	// there whether to set HTTP/2 up, and it runs without TLS first, for the node
	// in this process. A client would agree on h2 and get no answer.
	h2.NextProtos = append([]string{"h2"}, cfg.NextProtos...)
	h2.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if _, _, ok := gateway.ParsePreviewHost(normalizeTLSHost(hello.ServerName), domain); ok {
			return nil, nil
		}
		return h1, nil
	}
	return h2
}

// tlsBundle is the TLS setup of the gateway listener.
type tlsBundle struct {
	config      *tls.Config
	httpHandler http.Handler // :80 handler (acme mode only)
	publicURL   string       // acme: https://<API host>
	apiHost     string       // acme: certificate host
}

func buildTLSBundle(cfg *Config, st store.Store, log *slog.Logger) (*tlsBundle, error) {
	if log == nil {
		log = slog.Default()
	}
	var preview *certReloader
	if cfg.TLSPreviewCert != "" || cfg.TLSPreviewKey != "" {
		if cfg.TLSPreviewCert == "" || cfg.TLSPreviewKey == "" {
			return nil, errors.New("tls: --tls-preview-cert and --tls-preview-key must be set together")
		}
		r, err := newCertReloader(cfg.TLSPreviewCert, cfg.TLSPreviewKey, log)
		if err != nil {
			return nil, fmt.Errorf("tls preview certificate: %w", err)
		}
		preview = r
	}
	switch cfg.TLS {
	case TLSModeFiles:
		api, err := newCertReloader(cfg.TLSCert, cfg.TLSKey, log)
		if err != nil {
			return nil, err
		}
		src := &tlsCertSource{api: api, preview: preview, domain: cfg.Domain}
		return &tlsBundle{
			config: &tls.Config{
				GetCertificate: src.getCertificate,
				MinVersion:     tls.VersionTLS12,
				// HTTP/1.1 only: the node tunnel uses its Upgrade, which HTTP/2
				// doesn't have. For previews see previewHTTP2.
				NextProtos: []string{"http/1.1"},
			},
		}, nil
	case TLSModeACME:
		if !isRealDomain(cfg.Domain) {
			return nil, fmt.Errorf("tls=acme requires a real --domain (got %q)", cfg.Domain)
		}
		apiHost, publicURL := acmePublicURL(cfg.PublicURL, cfg.Domain)
		if preview == nil {
			if cfg.TLSPreviewACME {
				log.Warn("tls: per-host ACME preview certificates are enabled; sandbox ids are published in public Certificate Transparency logs (only for live preview_auth=token sandboxes)")
			} else {
				log.Warn("tls: no preview certificate configured; preview hosts (<port>-<id>.safepit.<domain>) will not get a certificate (set --tls-preview-cert/--tls-preview-key or --tls-preview-acme)")
			}
		}
		cacheDir := filepath.Join(cfg.DataDir, "acme")
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			return nil, err
		}
		if err := os.Chmod(cacheDir, 0o700); err != nil {
			return nil, err
		}
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			Cache:      autocert.DirCache(cacheDir),
			HostPolicy: acmeHostPolicy(st, cfg.Domain, apiHost, cfg.TLSPreviewACME),
			Email:      cfg.ACMEEmail,
			Client:     newACMEClient(cfg.ACMEDirectory),
		}
		httpHandler := m.HTTPHandler(httpsRedirectHandler())
		src := &tlsCertSource{acme: m, preview: preview, domain: cfg.Domain}
		return &tlsBundle{
			config: &tls.Config{
				GetCertificate: src.getCertificate,
				MinVersion:     tls.VersionTLS12,
				// Keep acme-tls/1 for TLS-ALPN-01 challenges; http/1.1 as above.
				NextProtos: []string{"http/1.1", acme.ALPNProto},
			},
			httpHandler: httpHandler,
			publicURL:   publicURL,
			apiHost:     apiHost,
		}, nil
	default:
		return nil, nil
	}
}

package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/store"
)

// freePort returns an address nothing listens on.
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// socketDir is a directory with a short path, which t.TempDir is not: that of
// a relay socket must stay under 104 bytes.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// checkPortFree fails when addr is still taken after a moment.
func checkPortFree(t *testing.T, addr string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			ln.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the port stays taken: %v", err)
		}
	}
}

// A start that fails says why, and gives back the port, the database and its
// temporary directory: whoever fixes the setting can start again right away.
func TestFailedStartLeavesNothing(t *testing.T) {
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "")
	t.Setenv("SAFEPIT_PREVIEW_SECRET", "")
	t.Setenv("SAFEPIT_DATABASE_URL", "")
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	defer func(tlsAddr, httpAddr string) { acmeTLSAddr, acmeHTTPAddr = tlsAddr, httpAddr }(acmeTLSAddr, acmeHTTPAddr)

	mkdir := func(name string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	touch := func(name string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		cfg   Config
		setup func(t *testing.T, dir string)
		want  string
	}{
		"unknown role":            {Config{Role: "proxy"}, nil, `unknown role "proxy"`},
		"ha node":                 {Config{Role: "node", HA: true}, nil, "--ha applies to the gateway"},
		"preview dns on a node":   {Config{Role: "node", PreviewDNS: "127.0.0.1:53"}, nil, "--preview-dns applies"},
		"node without a gateway":  {Config{Role: "node", JoinToken: "x"}, nil, "gateway URL is required"},
		"node without a token":    {Config{Role: "node", GatewayURL: "http://127.0.0.1:1"}, nil, "join token is required"},
		"bad preview dns":         {Config{PreviewDNS: "8.8.8.8:53", Domain: "example.com"}, nil, "private address"},
		"certificate without key": {Config{TLS: TLSModeAuto, TLSCert: "cert.pem"}, nil, "--tls-key"},
		"unreadable certificate":  {Config{TLS: TLSModeAuto, TLSCert: "/missing/cert.pem", TLSKey: "/missing/key.pem"}, nil, "/missing/cert.pem"},
		"half a preview certificate": {Config{TLS: TLSModeOff, TLSPreviewCert: "cert.pem"}, nil,
			"--tls-preview-cert and --tls-preview-key"},
		"unreadable preview certificate": {Config{TLSPreviewCert: "/missing/cert.pem", TLSPreviewKey: "/missing/key.pem"}, nil,
			"tls preview certificate"},
		"acme without a domain":             {Config{TLS: TLSModeACME}, nil, "requires a real --domain"},
		"acme cache that is a file":         {Config{TLS: TLSModeACME, Domain: "example.com"}, touch("acme"), "acme"},
		"acme with port 80 taken":           {Config{TLS: TLSModeACME, Domain: "example.com"}, nil, "http listener"},
		"port taken":                        {Config{Listen: busy.Addr().String()}, nil, "address already in use"},
		"unknown store":                     {Config{Store: "mysql"}, nil, `unknown store "mysql"`},
		"postgres without its address":      {Config{Store: "postgres"}, nil, "SAFEPIT_DATABASE_URL"},
		"sqlite below a file":               {Config{Store: "sqlite"}, nil, ""},
		"unreadable preview secret":         {Config{}, mkdir("preview-secret"), "preview-secret"},
		"unreadable cluster secret":         {Config{}, mkdir("cluster-secret"), "cluster-secret"},
		"ha without a shared store":         {Config{HA: true, Store: "memory"}, mkdir("snapshots"), "requires a shared SQL store"},
		"ha without a place for its socket": {Config{HA: true, Store: "sqlite"}, touch("replicas"), "replicas"},
		"unknown runtime":                   {Config{Role: "all", Runtime: "docker"}, nil, "docker"},
		"unknown snapshot store":            {Config{Role: "all", Runtime: "local", Snapshots: "ftp://x"}, nil, "unknown store"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := socketDir(t)
			tmp := filepath.Join(dir, "tmp")
			if err := os.Mkdir(tmp, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMPDIR", tmp)
			cfg := c.cfg
			cfg.Logger = slog.New(slog.DiscardHandler)
			if cfg.Role == "" {
				cfg.Role = "gateway"
			}
			if c.setup != nil {
				cfg.DataDir = filepath.Join(dir, "data")
				if err := os.Mkdir(cfg.DataDir, 0o700); err != nil {
					t.Fatal(err)
				}
				c.setup(t, cfg.DataDir)
			}
			if name == "sqlite below a file" {
				touch("file")(t, dir)
				cfg.DataDir = filepath.Join(dir, "file")
			}
			addr := freePort(t)
			acmeTLSAddr, acmeHTTPAddr = addr, busy.Addr().String()
			if cfg.Listen == "" {
				cfg.Listen = addr
			}
			a, err := Start(t.Context(), cfg)
			if err == nil {
				a.Close()
				t.Fatal("it started")
			}
			if a != nil {
				t.Error("an app came with the error")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q in it", err, c.want)
			}
			checkPortFree(t, addr)
			if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
				t.Errorf("left in the temporary directory: %v (%v)", left, err)
			}
			if socks, _ := filepath.Glob(filepath.Join(dir, "data", "replicas", "*")); len(socks) != 0 {
				t.Errorf("relay sockets left: %v", socks)
			}
		})
	}
}

// Without a role, a process is gateway and node at once.
func TestStartWithoutARoleRunsBoth(t *testing.T) {
	t.Setenv("TMPDIR", socketDir(t))
	a, err := Start(t.Context(), Config{Runtime: "local", Store: "memory", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	createAndExec(t, http.DefaultClient, a.URL, a.APIKey, "both")
	tmp := a.tmp
	if fi, err := os.Stat(tmp); tmp == "" || err != nil || !fi.IsDir() {
		t.Fatalf("temporary data dir %q: %v", tmp, err)
	}
	a.Close()
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temporary data dir stays after Close: %v", err)
	}
}

// In acme mode there is a second port, for http: it sends clients to https, and
// Shutdown closes it too.
func TestShutdownClosesBothPorts(t *testing.T) {
	defer func(tlsAddr, httpAddr string) { acmeTLSAddr, acmeHTTPAddr = tlsAddr, httpAddr }(acmeTLSAddr, acmeHTTPAddr)
	acmeTLSAddr, acmeHTTPAddr = freePort(t), freePort(t)
	a, err := Start(t.Context(), Config{
		Role: "gateway", Store: "memory", DataDir: t.TempDir(), TLS: TLSModeACME, Domain: "example.com",
		PublicURL: "https://boxes.example.com:8443/", Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.URL != "https://boxes.example.com:8443" {
		t.Errorf("url = %q, want the public one", a.URL)
	}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer hc.CloseIdleConnections()
	req, err := http.NewRequest("GET", "http://"+acmeHTTPAddr+"/v1/sandboxes", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "boxes.example.com"
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusMovedPermanently || loc != "https://boxes.example.com/v1/sandboxes" {
		t.Errorf("http answers %d to %q", resp.StatusCode, loc)
	}

	if err := a.Shutdown(t.Context()); err != nil {
		t.Error(err)
	}
	checkPortFree(t, acmeTLSAddr)
	checkPortFree(t, acmeHTTPAddr)
}

// Secrets given in the environment are used as they are, and none is written.
func TestSecretsFromTheEnvironment(t *testing.T) {
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "from-env")
	t.Setenv("SAFEPIT_PREVIEW_SECRET", "preview-env")
	cfg := &Config{DataDir: t.TempDir()}
	if s, err := clusterSecret(cfg); err != nil || s != "from-env" {
		t.Errorf("cluster secret %q %v", s, err)
	}
	if s, err := previewSecret(cfg); err != nil || s != "preview-env" {
		t.Errorf("preview secret %q %v", s, err)
	}
	cfg.PreviewSecret = "flag"
	if s, err := previewSecret(cfg); err != nil || s != "flag" {
		t.Errorf("preview secret with one in the config: %q %v", s, err)
	}
	if left, err := os.ReadDir(cfg.DataDir); err != nil || len(left) != 0 {
		t.Errorf("written: %v %v", left, err)
	}
}

// An empty file, as a full disk leaves one, is not a secret: it is replaced,
// once.
func TestEmptySecretFileIsReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	first, err := persistentSecret(path)
	if err != nil || len(first) != 64 {
		t.Fatalf("secret of %d bytes, %v", len(first), err)
	}
	if again, err := persistentSecret(path); err != nil || again != first {
		t.Errorf("the next start has another secret (%v)", err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v %v, want 0600", fi.Mode(), err)
	}
	if l, _ := os.ReadDir(filepath.Dir(path)); len(l) != 1 {
		t.Errorf("temporary files left: %v", l)
	}
	// Below a file there is no place for one.
	if _, err := persistentSecret(filepath.Join(path, "secret")); err == nil {
		t.Error("a secret that could not be saved was returned")
	}
}

func TestReadClusterSecretUnreadable(t *testing.T) {
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "")
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "cluster-secret"), 0o700); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadClusterSecret(dir); err == nil || strings.Contains(err.Error(), "start the server once") {
		t.Errorf("secret %q, err %v: want the read error", s, err)
	}
}

func TestStoreAddresses(t *testing.T) {
	const dsn = "postgres://app:hunter2@127.0.0.1:1/safepit?sslmode=disable&connect_timeout=1"
	t.Setenv("SAFEPIT_DATABASE_URL", dsn)
	for _, kind := range []string{"postgres", dsn} {
		st, err := openStore(t.Context(), &Config{Store: kind, DataDir: t.TempDir()})
		if err == nil {
			st.Close()
			t.Fatal("connected to a port nobody listens on")
		}
		if strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: %v, want where it tried to connect without the password", kind, err)
		}
	}
	path := filepath.Join(t.TempDir(), "elsewhere.json")
	st, err := openStore(t.Context(), &Config{Store: "file:" + path, DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateAPIKey(t.Context(), store.APIKey{ID: "k1", OwnerID: "o1", Hash: "h1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("file:<path> is not where the state went: %v", err)
	}
}

func TestLoopbackAddr(t *testing.T) {
	for in, want := range map[string]string{
		":8080":            "127.0.0.1:8080",
		"0.0.0.0:80":       "127.0.0.1:80",
		"[::]:80":          "127.0.0.1:80",
		"192.168.1.5:8080": "192.168.1.5:8080",
		"[::1]:8080":       "[::1]:8080",
		"nonsense":         "nonsense",
	} {
		if got := loopbackAddr(in); got != want {
			t.Errorf("loopbackAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSanitizeID(t *testing.T) {
	if got := sanitizeID("VPS 1.Example_com"); got != "vps1examplecom" {
		t.Errorf("got %q", got)
	}
	// A host name without a usable letter still gives an id, one of its own.
	a, b := sanitizeID("șțâ"), sanitizeID("")
	if !strings.HasPrefix(a, "node-") || !strings.HasPrefix(b, "node-") || a == b {
		t.Errorf("got %q and %q", a, b)
	}
}

func TestLocalListenerDialGivesUp(t *testing.T) {
	l := newLocalListener()
	if l.Addr().Network() != "unix" {
		t.Errorf("address %v", l.Addr())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if c, err := l.Dial(ctx); c != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("nobody accepts: %v %v", c, err)
	}
	l.Close()
	l.Close()
	if c, err := l.Dial(t.Context()); c != nil || !errors.Is(err, net.ErrClosed) {
		t.Errorf("after Close: %v %v", c, err)
	}
	if c, err := l.Accept(); c != nil || !errors.Is(err, net.ErrClosed) {
		t.Errorf("accept after Close: %v %v", c, err)
	}
}

// brokenStore is a store of which some calls fail, each with its error.
type brokenStore struct {
	*store.Memory
	get, set, create, lookup, list, keys error
	lose                                 bool // every swap is lost to another replica
}

func (b *brokenStore) GetSetting(ctx context.Context, key string) (string, error) {
	if b.get != nil {
		return "", b.get
	}
	return b.Memory.GetSetting(ctx, key)
}

func (b *brokenStore) SetSetting(ctx context.Context, key, value string) error {
	if b.set != nil {
		return b.set
	}
	return b.Memory.SetSetting(ctx, key, value)
}

func (b *brokenStore) SetSettingIfAbsent(ctx context.Context, key, value string) (bool, error) {
	if b.set != nil || b.lose {
		return false, b.set
	}
	return b.Memory.SetSettingIfAbsent(ctx, key, value)
}

func (b *brokenStore) SwapSetting(ctx context.Context, key, old, value string) (bool, error) {
	if b.set != nil || b.lose {
		return false, b.set
	}
	return b.Memory.SwapSetting(ctx, key, old, value)
}

func (b *brokenStore) CreateJoinToken(ctx context.Context, t store.JoinToken) error {
	if b.create != nil {
		return b.create
	}
	return b.Memory.CreateJoinToken(ctx, t)
}

func (b *brokenStore) GetJoinTokenByHash(ctx context.Context, hash string) (store.JoinToken, error) {
	if b.lookup != nil {
		return store.JoinToken{}, b.lookup
	}
	return b.Memory.GetJoinTokenByHash(ctx, hash)
}

func (b *brokenStore) ListJoinTokens(ctx context.Context) ([]store.JoinToken, error) {
	if b.list != nil {
		return nil, b.list
	}
	return b.Memory.ListJoinTokens(ctx)
}

func (b *brokenStore) ListAPIKeys(ctx context.Context) ([]store.APIKey, error) {
	if b.keys != nil {
		return nil, b.keys
	}
	return b.Memory.ListAPIKeys(ctx)
}

// usableTokens counts the join tokens somebody could still join with.
func usableTokens(t *testing.T, m *store.Memory) int {
	t.Helper()
	l, err := m.ListJoinTokens(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, tok := range l {
		if tok.RevokedAt == nil {
			n++
		}
	}
	return n
}

// A replica that can't agree on the shared join token doesn't start, and the
// token it made on the way is of no use to anybody.
func TestJoinTokenStoreErrors(t *testing.T) {
	broken := errors.New("the store is broken")
	const key = "cluster-secret-test"
	resolve := func(t *testing.T, b *brokenStore, explicit string) (joinTokenResolution, error) {
		return resolveHAJoinToken(t.Context(), b, b, key, explicit, "", time.Hour)
	}
	for name, c := range map[string]struct {
		b        *brokenStore
		explicit string
	}{
		"reading the setting":  {b: &brokenStore{get: broken}},
		"creating the token":   {b: &brokenStore{create: broken}},
		"installing the token": {b: &brokenStore{set: broken}},
		"saving a given token": {b: &brokenStore{set: broken}, explicit: "given"},
	} {
		t.Run(name, func(t *testing.T) {
			c.b.Memory = store.NewMemory()
			if got, err := resolve(t, c.b, c.explicit); !errors.Is(err, broken) || got != (joinTokenResolution{}) {
				t.Errorf("got %+v, %v", got, err)
			}
			if n := usableTokens(t, c.b.Memory); n != 0 {
				t.Errorf("%d tokens nobody knows still work", n)
			}
		})
	}
	t.Run("looking up the shared token", func(t *testing.T) {
		b := &brokenStore{Memory: store.NewMemory()}
		first, err := resolve(t, b, "")
		if err != nil {
			t.Fatal(err)
		}
		b.lookup = broken
		if _, err := resolve(t, b, ""); !errors.Is(err, broken) {
			t.Errorf("err = %v", err)
		}
		// The error is no reason to replace the token the nodes have.
		b.lookup = nil
		if again, err := resolve(t, b, ""); err != nil || again != first {
			t.Errorf("the shared token changed: %v", err)
		}
	})
	t.Run("losing every race", func(t *testing.T) {
		b := &brokenStore{Memory: store.NewMemory(), lose: true}
		if _, err := resolve(t, b, ""); err == nil {
			t.Error("agreed on a token that isn't the shared one")
		}
		if n := usableTokens(t, b.Memory); n != 0 {
			t.Errorf("%d tokens nobody knows still work", n)
		}
	})
	t.Run("a token of another cluster secret", func(t *testing.T) {
		b := &brokenStore{Memory: store.NewMemory()}
		enc, err := cluster.Encrypt("another secret", "spj_old")
		if err != nil {
			t.Fatal(err)
		}
		if err := b.SetSetting(t.Context(), joinTokenSettingKey, enc); err != nil {
			t.Fatal(err)
		}
		got, err := resolve(t, b, "")
		if err != nil || got.AppToken == "" || got.AppToken == "spj_old" {
			t.Fatalf("got %+v, %v", got, err)
		}
		if again, err := resolve(t, b, ""); err != nil || again != got {
			t.Errorf("the next replica has another token: %v", err)
		}
	})
	t.Run("a given token wins", func(t *testing.T) {
		b := &brokenStore{Memory: store.NewMemory()}
		if got, err := resolve(t, b, "given"); err != nil || got.AppToken != "given" || got.GatewayToken != "given" {
			t.Fatalf("got %+v, %v", got, err)
		}
		// The next replica, without the flag, takes it over.
		if got, err := resolve(t, b, ""); err != nil || got.AppToken != "given" || got.GatewayToken != "given" {
			t.Errorf("the next replica: %+v, %v", got, err)
		}
		if enc, err := b.GetSetting(t.Context(), joinTokenSettingKey); err != nil || strings.Contains(enc, "given") {
			t.Errorf("the token is stored in the clear: %v", err)
		}
	})
	t.Run("without ha", func(t *testing.T) {
		b := &brokenStore{Memory: store.NewMemory(), create: broken}
		if _, err := resolveNonHAJoinToken(t.Context(), b, "", "", 0); !errors.Is(err, broken) {
			t.Errorf("err = %v", err)
		}
		// The old tokens can't be listed: they end at their expiry, the start goes on.
		b.create, b.list = nil, broken
		got, err := resolveNonHAJoinToken(t.Context(), b, "", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		row, err := b.GetJoinTokenByHash(t.Context(), store.HashKey(got.AppToken))
		if err != nil || row.ExpiresAt != nil {
			t.Errorf("token without a TTL: %+v %v", row, err)
		}
	})
	t.Run("a store without join tokens", func(t *testing.T) {
		m := store.NewMemory()
		plain := struct{ store.Store }{m}
		if _, err := resolveNonHAJoinToken(t.Context(), plain, "", "", 0); err == nil {
			t.Error("without ha: made a token nobody can check")
		}
		if _, err := resolveHAJoinToken(t.Context(), plain, m, key, "", "", 0); err == nil {
			t.Error("with ha: made a token nobody can check")
		}
	})
}

// Not knowing whether the store has keys is no reason to make one.
func TestFirstKeyNeedsTheListOfKeys(t *testing.T) {
	broken := errors.New("the store is broken")
	b := &brokenStore{Memory: store.NewMemory(), keys: broken}
	a := &App{Store: b}
	if err := a.firstAPIKey(t.Context()); !errors.Is(err, broken) || a.APIKey != "" {
		t.Fatalf("err = %v", err)
	}
	if l, err := b.Memory.ListAPIKeys(t.Context()); err != nil || len(l) != 0 {
		t.Errorf("keys: %v %v", l, err)
	}
}

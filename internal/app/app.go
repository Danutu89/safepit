// Package app wires the gateway, a node and their stores into one process,
// for the three roles of the single `sp` binary:
//
//	all      gateway + node in one process (single VPS, dev, `sp run`)
//	gateway  control plane only (k3s Deployment)
//	node     safepitd only (k3s DaemonSet, or `sp join` on another VPS)
package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/telemetry"
)

// Config configures a process.
type Config struct {
	Role   string // all | gateway | node
	Listen string // gateway (or direct-mode node) listen address, e.g. ":8080"
	// AdminListen is where the admin API is served, with the TLS of the
	// gateway; "" = nowhere.
	AdminListen string
	// MetricsListen is where the metrics are served, without TLS and without a
	// key: an address of this machine or of a private network (metrics.go); "" =
	// nowhere, and nothing is counted.
	MetricsListen string
	// BackupStamp is a file that the backup changes each time it ended well.
	BackupStamp string
	// LoginURL is where people log in to get an API key (gateway.Config).
	LoginURL string
	// Region is the region of this installation ("" = none): gateway.Config.
	Region string
	// BrowserOrigins is gateway.Config.BrowserOrigins, separated by commas.
	BrowserOrigins string
	// PublicURL is how clients reach the gateway; defaults to the listen address.
	PublicURL string
	// DataDir holds state.json, snapshots and sandboxes. "" = temp, nothing kept.
	DataDir string
	// Snapshots is the snapshot store spec: "" = disk:<DataDir>/snapshots,
	// "disk:<dir>" or "s3://bucket/prefix?endpoint=…&region=…".
	Snapshots string
	// PreviewSecret signs preview tokens; empty = env SAFEPIT_PREVIEW_SECRET,
	// else generated once and persisted in <DataDir>/preview-secret.
	PreviewSecret string
	// ReaperInterval is how often the timeout_sec reaper runs (default 30s).
	ReaperInterval time.Duration
	// HistoryRetention is how long usage events and the rows of destroyed
	// sandboxes are kept (0 = for ever); at least minHistoryRetention.
	HistoryRetention time.Duration
	// EventRetention is how long the events of the admin API are kept (0 = 30
	// days); at least minHistoryRetention.
	EventRetention time.Duration
	// TunnelKeyCheck is how often an open TCP tunnel checks its API key
	// (default 30s).
	TunnelKeyCheck time.Duration
	// RateLimit / RateBurst configure the per-API-key in-memory token bucket;
	// Start refuses the values gateway.CheckRateLimit does.
	RateLimit float64
	RateBurst int
	// MaxSandboxesPerOwner caps live sandboxes per owner (0 = unlimited).
	MaxSandboxesPerOwner int
	// Store is a store DSN: "sqlite:<path>", "sqlite" (DataDir/safepit.db),
	// "file" (DataDir/state.json), "memory", "postgres://…" or "postgres"
	// (SAFEPIT_DATABASE_URL). "" keeps the legacy file store for tests.
	Store string
	// DBMaxConns is how many connections to Postgres this gateway opens at most
	// (0 = store.DefaultMaxConns).
	DBMaxConns int
	// Migrate is whether a SQL store whose schema is behind is brought up to
	// date at the start: "auto", or "off" to refuse it, but for an empty one.
	// "" is off with HA on Postgres, where other replicas may serve, else auto.
	Migrate string
	// HA runs the gateway as one of several replicas sharing the SQL store
	// (shared leases, rate limits, quotas and node routing via relay sockets).
	HA bool
	// DrainDelay is how long a replica that stops goes on serving everything, so
	// that the load balancer sees /readyz first (0 = not at all).
	DrainDelay time.Duration
	// RelayListen is the host:port on which this replica takes the requests of
	// replicas on other hosts, over TLS, instead of on a Unix socket in DataDir
	// ("" = the socket). RelayAdvertise is where they reach it, if elsewhere.
	RelayListen, RelayAdvertise string
	// ReusePort sets SO_REUSEPORT on the gateway listener so several gateway
	// processes can bind the same --listen port (linux/darwin only).
	ReusePort bool
	Domain    string
	// PreviewDNS is the private IP:port on which DNS queries for the preview
	// hosts are answered, with that IP ("" = off).
	PreviewDNS string
	TLS        string // auto | acme | files | off ("" = off)
	TLSCert    string // files: certificate PEM
	TLSKey     string // files: private key PEM
	// TLSPreviewCert/TLSPreviewKey are a wildcard certificate for preview
	// hosts (<port>-<id>.safepit.<domain>), hot-reloaded next to the API cert.
	TLSPreviewCert string
	TLSPreviewKey  string
	// TLSPreviewACME lets ACME issue per-host preview certificates, only for
	// live sandboxes with preview_auth: "token" (opt-in: CT logs leak the id).
	TLSPreviewACME bool
	ACMEEmail      string
	ACMEDirectory  string
	// ListenExplicit/PublicURLExplicit record whether --listen/--public-url
	// were given on the command line (ResolveTLSMode auto rules).
	ListenExplicit    bool
	PublicURLExplicit bool
	// Node token rotation/revocation (nodes.go, default off).
	NodeTokenTTL time.Duration
	// HeartbeatInterval overrides the node heartbeat interval (tests; default 10s).
	HeartbeatInterval time.Duration
	// Runtime: auto | firecracker | gvisor | local.
	Runtime string
	// NoJailer lets a node run Firecracker without its jailer.
	NoJailer bool
	// BootTimeout limits the start of a microVM; 0 is the runtime's default.
	BootTimeout time.Duration
	// RestoreConcurrency is how many snapshots Firecracker loads at once; 0 is
	// what is safe on this machine.
	RestoreConcurrency int
	// NoTemplateSnapshots boots every microVM instead of restoring a snapshot
	// of its template.
	NoTemplateSnapshots bool
	// NoFreePageReporting keeps the memory that a guest frees with its microVM
	// instead of giving it back to the machine.
	NoFreePageReporting bool
	// FirecrackerDirectIO keeps the disks of microVMs out of the page cache of the
	// machine.
	FirecrackerDirectIO bool
	// PortableCPU has microVMs see the features that several CPU models have.
	PortableCPU bool
	// OneCPUPerVM keeps each microVM on one CPU, whatever its size.
	OneCPUPerVM bool
	// ReadyVMs is how many microVMs a node keeps restored ahead of time, for the
	// next creates (Firecracker; 0 is none), and ReadyVMsMemory how many MiB
	// they may hold together (0 is runtime.DefaultReadyMemoryMiB).
	ReadyVMs, ReadyVMsMemory int
	// LiveResizeVCPUs and LiveResizeMemory (MiB) are how far a sandbox can grow
	// without a restart (Firecracker; 0 is not at all).
	LiveResizeVCPUs, LiveResizeMemory int
	// TemplateSnapshotsTrust is a PEM file of public keys: a node takes template
	// snapshots that one of them signed from its S3 snapshot store.
	// TemplateSnapshotsSign is one of a private key: the node publishes there what
	// it makes, signed with it. Empty is off.
	TemplateSnapshotsTrust, TemplateSnapshotsSign string
	// EgressAllowPrivate opens private addresses to the sandboxes of this
	// process's node whose policy leaves block_private out.
	EgressAllowPrivate bool
	JoinToken          string
	// JoinTokenTTL is the expiry of auto-generated join tokens (0 = no expiry).
	JoinTokenTTL time.Duration

	// Node role.
	GatewayURL   string
	AdvertiseURL string
	NodeID       string
	Capacity     int

	IdleTimeout    time.Duration
	HibernateAfter time.Duration
	TickInterval   time.Duration
	SharedCPU      node.CPUSettings
	// Resources counts nothing when it is zero: node.DefaultResources is what
	// the command line begins with.
	Resources node.ResourceSettings
	// EntryCheck is the entry test that a node has to pass before it takes
	// sandboxes (entrycheck.Short or Full); "" and entrycheck.Off = none.
	EntryCheck string
	// NodeLabels are what the node says of itself when it joins, see
	// proto.RegisterNodeRequest.
	NodeLabels proto.NodeLabels

	DefaultEgress *proto.EgressPolicy
	Logger        *slog.Logger
	// Telemetry is where traces, metrics and logs are sent over OTLP
	// (telemetry.go); without an endpoint, nowhere.
	Telemetry telemetry.Config

	// Instance names the server on its data directory, for a handover: "" = the
	// role. Several gateways of a data directory each need one.
	Instance string
	// NoHandover has the server not listen for a process that takes its place.
	NoHandover bool
	// HandedOverFor is how long this process keeps what is still open once
	// another one has its place (0 = DefaultDrainTimeout).
	HandedOverFor time.Duration
	// From is the running server whose place this one takes, see Precede.
	From *Predecessor

	metrics *metrics.Registry // nil without MetricsListen

	// gatewayDial connects the in-process node to its gateway (role all).
	gatewayDial   func(context.Context) (net.Conn, error)
	templateShare *runtime.TemplateShare
	openRuntime   func(pref, dataDir string, opts runtime.Options) (runtime.Runtime, error) // tests; nil = runtime.Open
	onStep        func(kind string, l *handover.Link)                                       // tests, see say
}

// App is a running process.
type App struct {
	// URL is the gateway's base URL (roles all and gateway).
	URL string
	// APIKey is the first key of a store that never had one. Its plaintext
	// exists only here.
	APIKey string
	// ExistingAPIKey is set when the store already had a key, so none was
	// created; APIKeysRevoked when in addition none of them is active.
	ExistingAPIKey bool
	APIKeysRevoked bool
	// JoinToken is what other nodes use with `sp join`.
	JoinToken string
	// AdminURL is where the admin API is, "" without one.
	AdminURL string
	// MetricsURL is where the metrics are, "" without any.
	MetricsURL string

	Gateway *gateway.Server
	Node    *node.Node
	Store   store.Store

	srv         *http.Server
	srvLocal    *http.Server // for the in-process node, which needs it until Close
	srvAdmin    *http.Server // --admin-listen
	srv80       *http.Server // acme mode: HTTP-01 + redirect to https
	srvMetrics  *http.Server // --metrics-listen
	lnMetrics   net.Listener
	telemetry   *telemetry.Provider // nil: nothing sent
	cancel      context.CancelFunc
	stopNode    context.CancelFunc // of a node, which Shutdown lets finish first
	stopReaper  context.CancelFunc // node.Run
	tmp         string
	listenURL   string
	localURL    string         // listenURL as the in-process node uses it
	local       *localListener // its private way in
	relaySocket string
	closeOnce   sync.Once

	// drain.go
	ports      []net.Listener // the gateway's
	stopDNS    context.CancelFunc
	conns      connStates
	drainDelay time.Duration

	// handover.go
	cfg              Config
	log              *slog.Logger
	since            time.Time
	waiting          bool // for the place of the process that runs still
	rt               runtime.Successor
	nodePort         net.Listener // of a node that the gateway dials
	named            []namedPort
	handlers         map[string]http.Handler // of its private door
	doors            []*handover.Door
	onOwn, onRelease []func()
	doorSrv          *http.Server
	doorPath         string
	older            atomic.Pointer[older]
	next             atomic.Pointer[next]
	handoverLn       *net.UnixListener
	handoverPath     string
	handing          sync.Mutex
	handed           chan struct{} // closed once another process has the place
	end              chan struct{}
	endOnce          sync.Once
}

// Start starts the process and returns once it serves requests. When ctx ends, so
// does a start that is still under way. Afterwards everything goes on until
// Shutdown, which lets commands finish, or Close.
func Start(ctx context.Context, cfg Config) (*App, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Role == "" {
		cfg.Role = "all"
	}
	if cfg.HA && cfg.Role == "node" {
		return nil, errors.New("ha: --ha applies to the gateway role (gateway or all), not node")
	}
	if cfg.Migrate != "" && cfg.Migrate != "auto" && cfg.Migrate != "off" {
		return nil, fmt.Errorf("--migrate %q: want auto or off", cfg.Migrate)
	}
	if cfg.Migrate != "" && cfg.Role == "node" {
		return nil, errors.New("--migrate applies to the gateway role (gateway or all), not node")
	}
	if err := checkDBMaxConns(&cfg); err != nil {
		return nil, err
	}
	if err := checkRelay(&cfg); err != nil {
		return nil, err
	}
	if cfg.PreviewDNS != "" && cfg.Role == "node" {
		return nil, errors.New("--preview-dns applies to the gateway role (gateway or all), not node")
	}
	if cfg.AdminListen != "" && cfg.Role == "node" {
		return nil, errors.New("--admin-listen applies to the gateway role (gateway or all), not node")
	}
	if cfg.LoginURL != "" && cfg.Role == "node" {
		return nil, errors.New("--login-url applies to the gateway role (gateway or all), not node")
	}
	if cfg.Instance != "" {
		if _, err := handover.SocketPath("/", cfg.Instance); err != nil || strings.Contains(cfg.Instance, "@") {
			return nil, fmt.Errorf("--instance %q: want a name like gateway-1", cfg.Instance)
		}
	}
	if cfg.HandedOverFor < 0 {
		return nil, fmt.Errorf("--handover-timeout %v: must not be negative", cfg.HandedOverFor)
	}
	if cfg.Region != "" && cfg.Role == "node" {
		return nil, errors.New("--region applies to the gateway role (gateway or all), not node")
	}
	if err := gateway.CheckRegion(cfg.Region); err != nil {
		return nil, err
	}
	if cfg.BrowserOrigins != "" && cfg.Role == "node" {
		return nil, errors.New("--browser-origins applies to the gateway role (gateway or all), not node")
	}
	if _, err := gateway.ParseBrowserOrigins(cfg.BrowserOrigins); err != nil {
		return nil, err
	}
	if err := gateway.CheckLoginURL(cfg.LoginURL); err != nil {
		return nil, err
	}
	if err := gateway.CheckRateLimit(cfg.RateLimit, cfg.RateBurst); err != nil {
		return nil, err
	}
	if err := checkNotNegative(&cfg); err != nil {
		return nil, err
	}
	if err := checkReadyVMs(&cfg); err != nil {
		return nil, err
	}
	share, err := templateShare(&cfg)
	if err != nil {
		return nil, err
	}
	cfg.templateShare = share
	a := &App{drainDelay: cfg.DrainDelay, log: cfg.Logger, since: time.Now(), waiting: cfg.From != nil,
		handed: make(chan struct{}), end: make(chan struct{})}
	if cfg.NodeID == "" {
		h, _ := os.Hostname()
		cfg.NodeID = sanitizeID(h)
	}
	a.cfg = cfg
	ctx, a.cancel = context.WithCancel(ctx)
	if cfg.DataDir == "" {
		d, err := os.MkdirTemp("", "sp-data-")
		if err != nil {
			return nil, err
		}
		a.tmp, cfg.DataDir = d, d
	}
	if err = a.openMetrics(&cfg); err == nil {
		err = a.startTelemetry(&cfg)
	}
	if err != nil {
		if cfg.From != nil {
			cfg.From.abort(err)
		}
		a.Close()
		return nil, err
	}
	switch cfg.Role {
	case "all":
		err = a.startGateway(ctx, &cfg)
		if err == nil && cfg.From != nil {
			err = a.firstAPIKey(ctx) // while nobody waits yet
		}
		if err == nil {
			cfg.GatewayURL = a.localURL
			cfg.AdvertiseURL = "" // in-process node uses the tunnel, like any joined VPS
			cfg.gatewayDial = a.local.Dial
			cfg.JoinToken = a.JoinToken
			err = a.startNode(ctx, &cfg)
		}
	case "gateway":
		err = a.startGateway(ctx, &cfg)
	case "node":
		err = a.startNode(ctx, &cfg)
	default:
		err = fmt.Errorf("unknown role %q (all | gateway | node)", cfg.Role)
	}
	if err == nil && a.Gateway != nil && !(cfg.From != nil && cfg.Role == "all") {
		err = a.firstAPIKey(ctx)
	}
	if err == nil && cfg.From != nil {
		err = a.takePlace(&cfg)
	}
	if err != nil {
		if cfg.From != nil {
			cfg.From.abort(err)
		}
		a.Close()
		return nil, err
	}
	a.serveMetrics()
	a.knownTelemetry()
	a.openHandover(&cfg)
	return a, nil
}

// firstAPIKey creates a key when the store never had one: without it nobody
// could call the API. A revoked key counts as one: whoever revoked the last
// key did not ask for another.
func (a *App) firstAPIKey(ctx context.Context) error {
	keys, err := a.Store.ListAPIKeys(ctx)
	if err != nil {
		return err
	}
	if leases, ok := a.Store.(store.LeaseStore); ok && len(keys) == 0 {
		// Replicas that start together take turns, and look again in theirs.
		done, err := firstKeyTurn(ctx, leases)
		if err != nil {
			return err
		}
		defer done()
		if keys, err = a.Store.ListAPIKeys(ctx); err != nil {
			return err
		}
	}
	if len(keys) == 0 {
		a.APIKey, err = a.Gateway.CreateAPIKey(ctx, "dev", "dev key")
		return err
	}
	a.ExistingAPIKey = true
	a.APIKeysRevoked = !slices.ContainsFunc(keys, func(k store.APIKey) bool { return k.RevokedAt == nil && k.SandboxID == "" })
	return nil
}

// firstKeyTurn waits until no other replica makes the first API key. One that
// died meanwhile holds the others up for as long as its lease lasts.
func firstKeyTurn(ctx context.Context, leases store.LeaseStore) (done func(), err error) {
	const name, ttl = "first-api-key", 15 * time.Second
	holder := rand.Text()
	for {
		got, err := leases.AcquireLease(ctx, name, holder, ttl, time.Now())
		if err != nil {
			return nil, err
		}
		if got {
			return func() { _ = leases.ReleaseLease(context.WithoutCancel(ctx), name, holder) }, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// openStore resolves Config.Store. A SQLite database without data imports a legacy
// DataDir/state.json once (the file is renamed to state.json.imported).
func openStore(ctx context.Context, cfg *Config) (store.Store, error) {
	kind := cfg.Store
	switch kind {
	case "", "file":
		return store.OpenFile(filepath.Join(cfg.DataDir, "state.json"))
	case "memory":
		return store.NewMemory(), nil
	case "sqlite":
		kind = "sqlite:" + filepath.Join(cfg.DataDir, "safepit.db")
	case "postgres":
		dsn := os.Getenv("SAFEPIT_DATABASE_URL")
		if dsn == "" {
			return nil, errors.New("store postgres: set --store=postgres://… or SAFEPIT_DATABASE_URL")
		}
		kind = dsn
	}
	if strings.HasPrefix(kind, "sqlite:") {
		path := strings.TrimPrefix(kind, "sqlite:")
		st, err := store.OpenWith(ctx, kind, migrateOptions(cfg, cfg.Migrate == "off"))
		if err != nil {
			return nil, err
		}
		// Imports only into a database without data, so a failed import is
		// retried at the next start instead of being skipped.
		if path != ":memory:" && path != "" {
			if err := store.ImportStateFile(ctx, st, filepath.Join(cfg.DataDir, "state.json")); err != nil {
				st.Close()
				return nil, err
			}
		}
		return st, nil
	}
	if strings.HasPrefix(kind, "postgres://") || strings.HasPrefix(kind, "postgresql://") {
		st, err := store.OpenWith(ctx, kind, migrateOptions(cfg, cfg.Migrate == "off" || cfg.Migrate == "" && cfg.HA))
		if pg, ok := st.(*store.SQL); ok && cfg.DBMaxConns > 0 {
			pg.SetMaxConns(cfg.DBMaxConns)
		}
		return st, err
	}
	if strings.HasPrefix(kind, "file:") || kind == "memory" {
		return store.Open(kind)
	}
	return nil, fmt.Errorf("unknown store %q", store.DSNKind(cfg.Store))
}

func checkDBMaxConns(cfg *Config) error {
	switch n := cfg.DBMaxConns; {
	case n == 0:
	case cfg.Role == "node":
		return errors.New("--db-max-conns applies to the gateway role (gateway or all), not node")
	case !isPostgres(cfg.Store):
		return errors.New("--db-max-conns is for a Postgres store: other stores have no connections to a server")
	case n < store.MinMaxConns || n > store.MaxMaxConns:
		return fmt.Errorf("--db-max-conns %d: must be from %d to %d (0 = the default, %d)", n, store.MinMaxConns, store.MaxMaxConns, store.DefaultMaxConns)
	}
	return nil
}

func migrateOptions(cfg *Config, off bool) store.MigrateOptions {
	log := cmp.Or(cfg.Logger, slog.Default())
	return store.MigrateOptions{
		OnlyNew:  off,
		BackedUp: func(path string) { log.Info("copied the database before its migration", "to", path) },
		Progress: func(p store.MigrationProgress) {
			if p.Retry != nil {
				log.Warn("a migration waits for another transaction", "version", p.Version, "tables", p.Tables, "error", p.Retry)
				return
			}
			log.Info("migrated the database", "version", p.Version, "tables", p.Tables, "took", p.Took)
		},
	}
}

// previewSecret resolves the preview token HMAC secret: flag/config, then
// env SAFEPIT_PREVIEW_SECRET, then <DataDir>/preview-secret, generating and
// persisting a random one when absent. The value is never logged.
func previewSecret(cfg *Config) (string, error) {
	secret := cfg.PreviewSecret
	if secret == "" {
		secret = os.Getenv("SAFEPIT_PREVIEW_SECRET")
	}
	if secret != "" {
		return secret, nil
	}
	return persistentSecret(filepath.Join(cfg.DataDir, "preview-secret"))
}

// persistentSecret returns the secret saved in path, creating a random one
// (0600) when there is none. Replicas starting together on one data dir end up
// with the same value: the first to link its complete file wins, the others
// read it. A file that exists but cannot be read is an error, never replaced:
// a new secret would invalidate everything made with the old one.
func persistentSecret(path string) (string, error) {
	read := func() (string, error) {
		b, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	if s, err := read(); err != nil || s != "" {
		return s, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*") // mode 0600
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	secret := randomHex("", 32)
	_, err = tmp.WriteString(secret + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if err := os.Link(tmp.Name(), path); err == nil {
		return secret, nil
	}
	if s, err := read(); err != nil || s != "" {
		return s, err // another replica was first
	}
	// An empty file, or a file system without hard links.
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return secret, nil
}

// clusterSecret resolves the HA cluster secret: env SAFEPIT_CLUSTER_SECRET, then
// <DataDir>/cluster-secret, generating and persisting a random one (0600)
// when absent. Replicas sharing a data dir use the same secret; it
// authenticates relay calls and encrypts the stored tokens. With or without
// HA it encrypts the credentials of the stored egress policies. Never logged.
func clusterSecret(cfg *Config) (string, error) {
	if secret := os.Getenv("SAFEPIT_CLUSTER_SECRET"); secret != "" {
		return secret, nil
	}
	return persistentSecret(filepath.Join(cfg.DataDir, "cluster-secret"))
}

// ReadClusterSecret returns the cluster secret of the server on dataDir, for a
// command that stores what the server has to decrypt. It never makes one: the
// server may have another, in its environment or in another directory.
func ReadClusterSecret(dataDir string) (string, error) {
	if secret := os.Getenv("SAFEPIT_CLUSTER_SECRET"); secret != "" {
		return secret, nil
	}
	path := filepath.Join(dataDir, "cluster-secret")
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	secret := strings.TrimSpace(string(b))
	if secret == "" {
		return "", fmt.Errorf("no cluster secret in %s: start the server once first, use its --data-dir, or set SAFEPIT_CLUSTER_SECRET as the server has it", path)
	}
	return secret, nil
}

// maxSocketPath is the longest path a Unix socket can have here: the size of
// sun_path without its final NUL (103 bytes on macOS, 107 on Linux).
const maxSocketPath = len(syscall.RawSockaddrUnix{}.Path) - 1

// relaySocketPath is where this replica's relay socket goes, or an error when
// the data dir is too long for one: the kernel would only say "invalid
// argument".
func relaySocketPath(dataDir, replicaID string) (string, error) {
	path := filepath.Join(dataDir, "replicas", replicaID+".sock")
	if over := len(path) - maxSocketPath; over > 0 {
		dir := filepath.Clean(dataDir)
		return "", fmt.Errorf("ha: --data-dir %s is too long: with --ha every gateway replica listens on a Unix socket in it, "+
			"and a socket path can have at most %d bytes on this system (%s has %d); use a --data-dir of at most %d bytes",
			dir, maxSocketPath, path, len(path), len(dir)-over)
	}
	return path, nil
}

// listenRelay binds this replica's relay Unix socket (mode 0600, stale socket
// removed first).
func listenRelay(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		os.Remove(path)
		return nil, err
	}
	return ln, nil
}

// idleTimeout closes keep-alive connections a client left idle; without it
// they hold a file descriptor for as long as the client likes. It is longer
// than the usual 60 s of the load balancers in front of a gateway.
const idleTimeout = 2 * time.Minute

// The addresses of acme mode: Let's Encrypt validates on these ports only.
var acmeTLSAddr, acmeHTTPAddr = ":443", ":80"

func (a *App) startGateway(ctx context.Context, cfg *Config) error {
	var replicaID, relaySocket string
	if cfg.HA {
		var err error
		replicaID = randomHex("r", 6)
		if cfg.RelayListen == "" {
			if relaySocket, err = relaySocketPath(cfg.DataDir, replicaID); err != nil {
				return err
			}
		}
	}
	// The names browsers send are compared with the domain as they are.
	cfg.Domain = normalizeTLSHost(cfg.Domain)
	mode := cfg.TLS
	if mode == "" {
		mode = TLSModeOff
	}
	if mode == TLSModeAuto {
		m, err := ResolveTLSMode(mode, cfg.TLSCert, cfg.TLSKey, cfg.Domain, cfg.ListenExplicit, cfg.PublicURLExplicit)
		if err != nil {
			return err
		}
		mode = m
	}
	if cfg.Domain == "" {
		cfg.Domain = "localhost"
	}
	var dns *previewDNS
	if cfg.PreviewDNS != "" {
		addr, err := parsePreviewDNS(cfg.PreviewDNS, cfg.Domain)
		if err != nil {
			return err
		}
		dns = &previewDNS{addr: addr, domain: cfg.Domain, retry: previewDNSRetry, log: cfg.Logger}
	}
	st, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	a.Store = st
	observeStore(cfg.metrics, st)
	tlsCfg := *cfg
	tlsCfg.TLS = mode
	bundle, err := buildTLSBundle(&tlsCfg, st, cfg.Logger)
	if err != nil {
		st.Close()
		return err
	}

	listen := cfg.Listen
	if mode == TLSModeACME {
		listen = acmeTLSAddr
	} else if listen == "" {
		listen = "127.0.0.1:0"
	}
	ln, err := a.listen(cfg, "public", listen)
	if err != nil {
		st.Close()
		return err
	}
	var ln80 net.Listener
	if mode == TLSModeACME {
		ln80, err = a.listen(cfg, "http80", acmeHTTPAddr)
		if err != nil {
			ln.Close()
			st.Close()
			return fmt.Errorf("tls acme: http listener: %w", err)
		}
	}
	var lnAdmin net.Listener
	if cfg.AdminListen != "" {
		if lnAdmin, err = a.listen(cfg, "admin", cfg.AdminListen); err != nil {
			ln.Close()
			if ln80 != nil {
				ln80.Close()
			}
			st.Close()
			return fmt.Errorf("admin API: %w", err)
		}
	}
	closeLn := func() {
		ln.Close()
		if lnAdmin != nil {
			lnAdmin.Close()
		}
		if ln80 != nil {
			ln80.Close()
		}
	}
	scheme := "http"
	if mode == TLSModeFiles || mode == TLSModeACME {
		scheme = "https"
	}
	a.listenURL = scheme + "://" + loopbackAddr(ln.Addr().String())
	// Always plain: the connection never leaves the process. The address only
	// identifies the gateway in the node's token file.
	a.localURL = "http://" + loopbackAddr(ln.Addr().String())
	if mode == TLSModeACME {
		a.URL = strings.TrimRight(bundle.publicURL, "/")
	} else {
		a.URL = strings.TrimRight(cfg.PublicURL, "/")
		if a.URL == "" {
			a.URL = a.listenURL
		}
	}
	secret, err := previewSecret(cfg)
	if err != nil {
		closeLn()
		st.Close()
		return err
	}
	// Without HA too: the same data dir keeps its key when HA is turned on.
	policyKey, err := clusterSecret(cfg)
	if err != nil {
		closeLn()
		st.Close()
		return err
	}
	if err := claimRegion(ctx, st, cfg.Region); err != nil {
		closeLn()
		st.Close()
		return err
	}
	origins, err := gateway.ParseBrowserOrigins(cfg.BrowserOrigins) // checked by Start
	if err != nil {
		closeLn()
		st.Close()
		return err
	}
	gcfg := gateway.Config{
		BrowserOrigins:       origins,
		Store:                st,
		Domain:               cfg.Domain,
		PublicURL:            a.URL,
		DefaultEgress:        cfg.DefaultEgress,
		PolicyKey:            policyKey,
		PreviewSecret:        secret,
		ReaperInterval:       cfg.ReaperInterval,
		HistoryRetention:     cfg.HistoryRetention,
		EventRetention:       cfg.EventRetention,
		LoginURL:             cfg.LoginURL,
		Region:               cfg.Region,
		TunnelKeyCheck:       cfg.TunnelKeyCheck,
		RateLimit:            cfg.RateLimit,
		RateBurst:            cfg.RateBurst,
		MaxSandboxesPerOwner: cfg.MaxSandboxesPerOwner,
		HA:                   cfg.HA,
		Standby:              cfg.From != nil && !cfg.HA, // with it they take turns
		NodeTokenTTL:         cfg.NodeTokenTTL,
		HeartbeatInterval:    cfg.HeartbeatInterval,
		Metrics:              metrics.NewGateway(cfg.metrics),
		Logger:               cfg.Logger,
	}
	var joinTokenStatic string
	if cfg.HA {
		if sh, ok := st.(store.SharedStore); !ok || !sh.Shared() {
			closeLn()
			st.Close()
			return errors.New("ha: --ha requires a shared SQL store (sqlite:<path> or postgres://…)")
		}
		replicas, ok := st.(store.ReplicaStore)
		if !ok {
			closeLn()
			st.Close()
			return errors.New("ha: store does not support replicas (use sqlite or postgres)")
		}
		if _, ok := st.(store.LeaseStore); !ok {
			closeLn()
			st.Close()
			return errors.New("ha: store does not support leases (use sqlite or postgres)")
		}
		if _, ok := st.(store.NodeRouteStore); !ok {
			closeLn()
			st.Close()
			return errors.New("ha: store does not support node routes (use sqlite or postgres)")
		}
		settings, ok := st.(store.SettingsStore)
		if !ok {
			closeLn()
			st.Close()
			return errors.New("ha: store does not support settings (use sqlite or postgres)")
		}
		csec := policyKey
		if cfg.RelayListen != "" {
			if err := checkSharedSecret(ctx, replicas, settings, csec); err != nil {
				closeLn()
				st.Close()
				return err
			}
		}
		jt, err := resolveHAJoinToken(ctx, st, settings, csec, cfg.JoinToken, cfg.Region, cfg.JoinTokenTTL)
		if err != nil {
			closeLn()
			st.Close()
			return err
		}
		a.JoinToken = jt.AppToken
		joinTokenStatic = jt.GatewayToken
		var relayLn net.Listener
		if cfg.RelayListen != "" {
			relayLn, gcfg.RelayAdvertise, err = listenNetworkRelay(ctx, cfg)
		} else {
			relayLn, err = listenRelay(relaySocket)
		}
		if err != nil {
			closeLn()
			st.Close()
			return err
		}
		a.relaySocket = relaySocket
		gcfg.ReplicaID = replicaID
		gcfg.Host, _ = os.Hostname()
		gcfg.Instance = instanceOf(cfg)
		gcfg.RelaySocket = relaySocket
		gcfg.RelayListener = relayLn
		gcfg.ClusterSecret = csec
	} else {
		jt, err := a.nonHAJoinToken(ctx, st, cfg)
		if err != nil {
			closeLn()
			st.Close()
			return err
		}
		a.JoinToken = jt.AppToken
		joinTokenStatic = jt.GatewayToken
	}
	gcfg.JoinToken = joinTokenStatic
	gw, err := gateway.New(gcfg)
	if err != nil {
		if gcfg.RelayListener != nil {
			gcfg.RelayListener.Close()
		}
		closeLn()
		st.Close()
		return err
	}
	a.Gateway = gw
	gw.ShowMetrics(cfg.metrics)
	if gcfg.Standby {
		a.release(cfg, gw.Start)
	}
	api := gw.NoTunnels(a.door(gateway.PublicDoor, gw.Handler()))
	a.door(gateway.NodesDoor, gw.NodesHandler())
	for _, l := range []net.Listener{ln, ln80, lnAdmin} {
		if l != nil {
			a.ports = append(a.ports, l)
		}
	}
	a.srv = &http.Server{Handler: api, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: idleTimeout, ConnState: a.conns.note}
	if bundle != nil {
		a.srv.TLSConfig = previewHTTP2(bundle.config, cfg.Domain)
		// What browsers expect. A page with more waits for an answer to end.
		a.srv.HTTP2 = &http.HTTP2Config{MaxConcurrentStreams: 100}
	}
	if ln80 != nil {
		a.srv80 = &http.Server{Handler: a.door("http80", bundle.httpHandler), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: idleTimeout, ConnState: a.conns.note}
		a.own(cfg, func() { go a.srv80.Serve(ln80) })
	}
	if lnAdmin != nil {
		a.AdminURL = scheme + "://" + loopbackAddr(lnAdmin.Addr().String())
		a.srvAdmin = &http.Server{Handler: a.door("admin", gw.AdminHandler()), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: idleTimeout, ConnState: a.conns.note}
		if bundle != nil {
			a.srvAdmin.TLSConfig = bundle.config.Clone()
			a.own(cfg, func() { go a.srvAdmin.ServeTLS(lnAdmin, "", "") })
		} else {
			if ip := net.ParseIP(hostOf(lnAdmin.Addr().String())); ip == nil || !ip.IsLoopback() {
				cfg.Logger.Warn("the admin API is served without TLS: whoever can read this network gets the admin token", "addr", lnAdmin.Addr().String())
			}
			a.own(cfg, func() { go a.srvAdmin.Serve(lnAdmin) })
		}
	}
	a.local = newLocalListener()
	a.srvLocal = &http.Server{Handler: api, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: idleTimeout}
	go a.srvLocal.Serve(a.local)
	if bundle != nil {
		a.own(cfg, func() { go a.srv.ServeTLS(ln, "", "") })
	} else {
		a.own(cfg, func() { go a.srv.Serve(ln) })
	}
	if dns != nil {
		dnsCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
		a.stopDNS = stop
		a.release(cfg, func() { go dns.run(dnsCtx) }) // it can't share its port
	}
	return nil
}

func (a *App) startNode(ctx context.Context, cfg *Config) error {
	starting := ctx
	ctx, a.stopNode = context.WithCancel(context.WithoutCancel(starting))
	defer context.AfterFunc(starting, a.stopNode)()
	if cfg.GatewayURL == "" {
		return errors.New("node: gateway URL is required")
	}
	if cfg.JoinToken == "" {
		return errors.New("node: join token is required")
	}
	snaps, err := snapshot.Open(cfg.Snapshots, cfg.DataDir)
	if err != nil {
		return err
	}
	observeSnapshots(cfg.metrics, snaps)
	var lnNode net.Listener
	if cfg.AdvertiseURL != "" && cfg.Role == "node" {
		// Direct mode: the gateway dials us (k3s pod network).
		if lnNode, err = a.listen(cfg, "node", orDefault(cfg.Listen, ":7070")); err != nil {
			return err
		}
		a.nodePort = lnNode
	}
	var lock *os.File
	if cfg.From != nil {
		if lock, err = cfg.From.settle(); err != nil {
			return err
		}
	}
	// The VMs a previous node left running wait for this one to adopt them,
	// unless the data directory goes with this process (see node.Config).
	open := cfg.openRuntime
	if open == nil {
		open = runtime.Open
	}
	rt, err := open(cfg.Runtime, cfg.DataDir, runtime.Options{NoJailer: cfg.NoJailer, BootTimeout: cfg.BootTimeout,
		NoTemplateSnapshots: cfg.NoTemplateSnapshots, NoFreePageReporting: cfg.NoFreePageReporting, DirectIO: cfg.FirecrackerDirectIO,
		PortableCPU: cfg.PortableCPU, OneCPUPerVM: cfg.OneCPUPerVM, Restores: cfg.RestoreConcurrency, KeepRunning: a.tmp == "",
		ReadyVMs: cfg.ReadyVMs, ReadyMemoryMiB: cfg.ReadyVMsMemory,
		LiveMaxVCPUs: cfg.LiveResizeVCPUs, LiveMaxMemoryMiB: cfg.LiveResizeMemory, Share: cfg.templateShare, Lock: lock})
	if err != nil {
		return err
	}
	a.rt, _ = rt.(runtime.Successor)
	if cfg.ReadyVMs > 0 && rt.Name() != "firecracker" {
		cfg.Logger.Warn("--ready-vms does nothing here: only Firecracker has ready VMs", "runtime", rt.Name())
	}
	if cfg.LiveResizeVCPUs+cfg.LiveResizeMemory > 0 && rt.Name() != "firecracker" {
		cfg.Logger.Warn("--live-resize-vcpus-max and --live-resize-memory-max do nothing here: only Firecracker can resize a sandbox", "runtime", rt.Name())
	}
	if cfg.templateShare != nil && rt.Name() != "firecracker" {
		cfg.Logger.Warn("--template-snapshots-trust and --template-snapshots-sign do nothing here: only Firecracker has template snapshots", "runtime", rt.Name())
	}
	if fc, ok := rt.(*runtime.Firecracker); ok && fc.Jailer == "" {
		cfg.Logger.Warn("Firecracker runs WITHOUT its jailer (--no-jailer): a guest that breaks out of its VM " +
			"has the rights of this process, and nothing limits the CPU and memory of a VM's process")
	}
	var from *node.Takeover
	if cfg.From != nil {
		if from, err = cfg.From.takeNode(); err != nil {
			if a.rt != nil {
				a.rt.Retire() // the sandboxes are the other process's
			}
			return err
		}
	}
	// A temporary data directory goes with this process, and so do its
	// sandboxes.
	stateDir := cfg.DataDir
	if a.tmp != "" {
		stateDir = ""
	}
	entry, err := nodeEntry(cfg, rt.Name())
	if err != nil {
		return err
	}
	n := node.New(node.Config{
		ID:             cfg.NodeID,
		From:           from,
		Runtime:        rt,
		Snapshots:      snaps,
		Capacity:       cfg.Capacity,
		IdleTimeout:    cfg.IdleTimeout,
		HibernateAfter: cfg.HibernateAfter,
		TickInterval:   cfg.TickInterval,
		SharedCPU:      cfg.SharedCPU,
		Resources:      cfg.Resources,
		Entry:          entry,
		Labels:         cfg.NodeLabels,
		TokenPath:      filepath.Join(cfg.DataDir, "node-token"),
		StateDir:       stateDir,
		// The default store is in the data directory.
		SnapshotsPrivate:   cfg.Snapshots == "",
		EgressAllowPrivate: cfg.EgressAllowPrivate,
		Metrics:            metrics.NewNode(cfg.metrics),
		Logger:             cfg.Logger,
	})
	a.Node = n
	n.ShowMetrics(cfg.metrics)
	metrics.AddHost(cfg.metrics, cfg.DataDir, cfg.Resources.PortMbps)
	if a.handlers == nil {
		a.handlers = map[string]http.Handler{}
	}
	a.handlers["node"] = n.Handler() // it sends on by itself, see node.Moved
	if lnNode != nil {
		a.srv = &http.Server{Handler: n.Handler(), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: idleTimeout, ConnState: a.conns.note}
		a.own(cfg, func() { go a.srv.Serve(lnNode) })
	}
	runCtx, stopReaper := context.WithCancel(ctx)
	a.stopReaper = stopReaper
	join := func() error {
		go n.Run(runCtx)
		return n.Join(ctx, node.JoinConfig{
			GatewayURL:   strings.TrimRight(cfg.GatewayURL, "/"),
			JoinToken:    cfg.JoinToken,
			AdvertiseURL: cfg.AdvertiseURL,
			Dial:         cfg.gatewayDial,
			KeepTrying:   cfg.From != nil,
		})
	}
	if cfg.From == nil {
		return join()
	}
	a.own(cfg, func() { _ = join() }) // it tries until it can
	return nil
}

// cutGrace is how long the requests whose command is cut have to say so.
const cutGrace = 500 * time.Millisecond

// Shutdown stops accepting new connections, drains in-flight requests until
// ctx is done, then releases HA leases/replica state and closes everything. A
// replica first lets the others take over, and waits for all it has
// (drainReplica).
//
// A node stays until the requests that do something have ended (gateway.Drain,
// node.Drain), or ctx has. Then it goes, and cuts what is left: terminals,
// tunnels, previews, logs that are followed.
func (a *App) Shutdown(ctx context.Context) error {
	var drained error
	switch {
	case a.Gateway != nil && a.Gateway.ReplicaID() != "":
		drained = a.drainReplica(ctx)
	case a.Gateway == nil && a.Node != nil:
		drained = a.drainNode(ctx)
	case a.stopNode != nil:
		a.stopReaper()
		go func() {
			a.Gateway.Drain(ctx)
			a.awaitOlder(ctx)
			a.stopNode()
		}()
	}
	a.stopPreviewDNS()
	var err error
	if a.srv != nil {
		err = shutdown(ctx, a.srv)
	}
	if err != nil && a.stopNode != nil {
		// The commands are cut now. Whoever has no answer yet still gets the error.
		a.stopNode()
		grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), cutGrace)
		a.srv.Shutdown(grace)
		cancel()
	}
	for _, srv := range []*http.Server{a.srv80, a.srvAdmin} {
		if srv == nil {
			continue
		}
		if e := shutdown(ctx, srv); err == nil {
			err = e
		}
	}
	a.awaitOlder(ctx)
	a.Close()
	return cmp.Or(drained, err)
}

// Close stops everything and destroys the local sandboxes, except, in a
// persistent data directory, the hibernated ones and the Firecracker VMs that
// the next process adopts. It is idempotent.
func (a *App) Close() error {
	a.closeOnce.Do(func() {
		defer a.stopTelemetry() // last: what the rest says as it ends is sent
		a.closeHandover()
		if a.cancel != nil {
			a.cancel()
		}
		if a.stopNode != nil {
			a.stopNode()
		}
		a.stopPreviewDNS()
		if a.srv != nil {
			a.srv.Close()
		}
		if a.srvLocal != nil {
			a.srvLocal.Close()
		}
		if a.srv80 != nil {
			a.srv80.Close()
		}
		if a.srvAdmin != nil {
			a.srvAdmin.Close()
		}
		if a.srvMetrics != nil {
			a.srvMetrics.Close()
		}
		for _, p := range a.named {
			p.ln.Close() // those that were never served
		}
		if a.Gateway != nil {
			a.Gateway.Close()
		}
		if a.relaySocket != "" {
			os.Remove(a.relaySocket)
		}
		if a.Node != nil {
			a.Node.Close()
		}
		if a.Node != nil && a.Gateway != nil && a.Store != nil && !a.waiting && a.next.Load() == nil {
			// role=all: the bundled node stops with this process. Mark its
			// row stale so a restarted process can register the same id with
			// the join token instead of waiting out the heartbeat TTL.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if n, err := a.Store.GetNode(ctx, a.Node.ID()); err == nil {
				n.LastHeartbeat = time.Unix(1, 0).UTC()
				a.Store.UpsertNode(ctx, n)
			}
			cancel()
		}
		if a.Store != nil {
			a.Store.Close()
		}
		if a.tmp != "" {
			os.RemoveAll(a.tmp)
		}
	})
	return nil
}

func hostOf(addr string) string {
	host, _, _ := net.SplitHostPort(addr)
	return host
}

func loopbackAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "node-" + randomHex("", 4)
	}
	return b.String()
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func randomHex(prefix string, n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

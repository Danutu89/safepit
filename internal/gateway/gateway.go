// Package gateway is the control plane: the public REST API, the MCP
// endpoint, wildcard preview routing, API-key auth, node registration and
// scheduling. It keeps state in a store.Store and talks to nodes over their
// internal API (direct or through the outbound tunnel).
package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/guest"
	takeover "github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/openset"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/telemetry"
	"github.com/Danutu89/safepit/internal/transport"
	"github.com/Danutu89/safepit/internal/version"
)

// maxTimeoutSec bounds timeout_sec well below what overflows time.Duration.
const maxTimeoutSec = 10 * 365 * 24 * 3600

// Config configures the gateway.
type Config struct {
	Store store.Store
	// Domain is the preview domain: <port>-<id>.safepit.<Domain>.
	Domain string
	// PublicURL is how clients reach the gateway (scheme and port are
	// reused for preview URLs), e.g. https://api.safepit.example.com.
	PublicURL string
	// JoinToken is the explicit static join token (--join-token /
	// SAFEPIT_JOIN_TOKEN): accepted without expiry. Auto-generated join tokens
	// live in the join_tokens table and are consumed there.
	JoinToken string
	// NodeTokenTTL rotates a node's token once it is older than this
	// (0 = rotation off); the heartbeat response carries the pending token.
	NodeTokenTTL time.Duration
	// HeartbeatInterval is what nodes are told to heartbeat every
	// (default 10s).
	HeartbeatInterval time.Duration
	// DefaultTemplate is used when a create request names none.
	DefaultTemplate string
	// DefaultEgress applies when a create request has no egress policy.
	// nil = deny all outbound traffic.
	DefaultEgress *proto.EgressPolicy
	// PolicyKey encrypts the credentials of the egress policies in the store
	// and the named secrets. Empty generates one that lasts as long as this
	// gateway.
	PolicyKey string
	// PreviewSecret signs preview tokens (HMAC-SHA256). Empty generates an
	// ephemeral secret; the app persists one in the data dir.
	PreviewSecret string
	// ReaperInterval is how often expired (timeout_sec) sandboxes are
	// destroyed. 0 = default 30s; negative disables the reaper.
	ReaperInterval time.Duration
	// HistoryRetention is how long usage events and the rows of destroyed
	// sandboxes are kept (0 = for ever). What is older is deleted.
	HistoryRetention time.Duration
	// EventRetention is how long the events of the admin API are kept (default
	// 30 days).
	EventRetention time.Duration
	// LoginURL is the issuer (RFC 8414) that `sp login` gets API keys from, ""
	// for none.
	LoginURL string
	// Region is in the API keys and join tokens that this gateway makes, "" for
	// none (region.go). Whoever starts it has called ClaimRegion.
	Region string
	// TunnelKeyCheck is how often an open TCP tunnel checks that its API key
	// was not revoked (0 = 30s).
	TunnelKeyCheck time.Duration
	// OwnerCheck is how often the gateway looks for owners that were suspended
	// or came back (0 = 2s).
	OwnerCheck time.Duration
	// QueuePoll is how often the gateway looks whether a sandbox that waits can
	// start, besides when a place gets free on this replica.
	QueuePoll time.Duration
	// MoveCheck is how often the gateway looks for sandboxes that somebody asked
	// to move (0 = every second).
	MoveCheck time.Duration
	// RateLimit is the per-API-key request rate limit in req/s (0 = off).
	// New refuses the values CheckRateLimit does.
	RateLimit float64
	// RateBurst is the token bucket size (0 = ceil(RateLimit), at least 1).
	RateBurst int
	// MaxSandboxesPerOwner caps live sandboxes per owner (0 = unlimited).
	MaxSandboxesPerOwner int
	// HA enables multi-replica coordination: shared rate-limit windows,
	// leader leases, replica heartbeats and node relay. Requires a SQL store.
	HA bool
	// Standby leaves what the gateway does by itself to Start: another process
	// still does it.
	Standby bool
	// ReplicaID identifies this gateway process in the shared store (empty =
	// generated). RelaySocket is the Unix socket path served for other
	// replicas (RelayListener is the already-bound listener); ClusterSecret
	// authenticates relay calls and derives node/join tokens (app persists
	// it in <data-dir>/cluster-secret, 0600, never logged).
	ReplicaID     string
	RelaySocket   string
	RelayListener net.Listener
	ClusterSecret string
	// RelayAdvertise is set for replicas on several hosts: the host:port at
	// which the others reach RelayListener, which is then a TCP listener
	// without TLS (relay.go adds it). There is no RelaySocket.
	RelayAdvertise string
	// Host and Instance say in the replicas table which process this one is: the
	// name of its machine, and the --instance there.
	Host, Instance string
	// BrowserOrigins are the origins whose pages may use browser tokens, as
	// ParseBrowserOrigins returns them. None: there are no such tokens.
	BrowserOrigins []string
	// WebhooksAnywhere lets webhooks go to http URLs and private addresses. It
	// is for tests: whoever has an API key could reach what the gateway does.
	WebhooksAnywhere bool
	// Metrics counts what the gateway does; nil doesn't.
	Metrics *metrics.Gateway
	Logger  *slog.Logger
}

// Server is the gateway.
type Server struct {
	cfg   Config
	log   *slog.Logger
	nodes *registry
	mux   *http.ServeMux
	admin *http.ServeMux // the admin API (admin.go)

	previewSecret string
	runKey        string   // for requests with run (run.go)
	mcpClientKey  string   // signs what an MCP client says of itself (attribution.go)
	touching      sync.Map // the keys whose last use is being noted
	streamKey     string   // signs the links to desktops (desktop_stream.go)
	viewers       viewers  // who has one open
	limiter       *rateLimiter
	rateStore     store.RateLimitStore // shared fixed-window limiter (HA + SQL store)
	rateWindow    int64                // length of its window, in seconds
	rateLimit     int                  // requests allowed per window
	ownerLocks    keyedMutex           // by owner id (quota check + create, non-SQL fallback)
	egressLocks   keyedMutex           // by sandbox id (lockEgress)
	policyKey     string               // seals credentials (policy.go)
	// snapshotKeyKey seals the keys of snapshots, "" without a cluster secret
	// (snapshot_keys.go).
	snapshotKeyKey string
	secretKey      string // seals named secrets (secrets.go)
	authKey        string // seals the sessions of agents (auth_profiles.go)
	savingAuth     atomic.Bool

	// webhooks.go
	webhookKey    string // seals their secrets
	hooks         hookCache
	hookKick      chan struct{} // wakes webhookLoop
	hookStore     chan struct{} // the attempts that use the store
	queueKick     chan struct{} // wakes queueLoop
	queueSeen     atomic.Bool   // somebody waited when it last looked
	hookClient    *http.Client
	hookLocks     keyedMutex // by webhook id
	eventLocks    keyedMutex // by sandbox id
	toldUpTo      sync.Map   // node id -> the last event of its unfinished request that is dealt with
	hooksPrunedAt time.Time  // only for the reaper

	authSavedAt time.Time // only for the reaper

	pruningHistory  atomic.Bool
	historyPrunedAt time.Time    // only for the reaper
	leftoversAt     atomic.Int64 // when the bucket was gone through last, in Unix ns
	eventState                   // events.go
	pruningEvents   atomic.Bool
	eventsPrunedAt  time.Time      // only for the reaper
	activity        activityWriter // key_activity.go

	// HA (cluster.go)
	ha            bool
	replicaID     string
	startedAt     time.Time
	clusterSecret string
	relayAddr     string
	relaySrv      *http.Server
	relayNetwork  bool                   // relayAddr is on the network (relay.go)
	relayID       *cluster.RelayIdentity // nil with a secret too short for one
	replicaStore  store.ReplicaStore
	leaseStore    store.LeaseStore
	routeStore    store.NodeRouteStore
	leader        atomic.Bool
	baseCtx       context.Context
	baseCancel    context.CancelFunc
	loopCtx       context.Context // of what the gateway starts by itself; Drain ends it
	loopCancel    context.CancelFunc
	underWay      underWay                         // stopping.go
	open          openset.Set                      // open.go
	moved         atomic.Pointer[takeover.Forward] // handover.go
	nodeCalls     sync.RWMutex                     // held for writing between GiveNodes and Moved
	nodesGiven    bool
	replaced      atomic.Bool     // Moved was called
	movedOn       chan struct{}   // closed once moved is set
	handover      handover        // draining.go
	moves         moves           // moves.go
	keepCtx       context.Context // of replicaKeeper, which LeaveCluster ends
	keepCancel    context.CancelFunc
	keeperGone    chan struct{} // closed once it has ended
	leaseGone     chan struct{} // closed once the lease is given up and nothing reaps
	wg            sync.WaitGroup

	routesMu     sync.Mutex
	routesSyncMu sync.Mutex
	routesKnown  map[string]bool
	lastRoutes   map[string]int
	lastRoutesAt time.Time // when lastRoutes was written (guarded by routesSyncMu)

	relayMu    sync.Mutex
	relayConns map[string]*nodeConn
	relayPeers map[string]*relayPeer // by relayPeerKey

	// Node token rotation/revocation (nodes.go).
	nodeTokenTTL      time.Duration
	heartbeatInterval time.Duration
	pendingMu         sync.Mutex
	pendingPlain      map[string]pendingPlainToken // non-HA pending token plaintext by node id

	// Comparing what nodes hold with the records (lost.go).
	heldMu      sync.Mutex
	heldChecks  map[string]bool            // nodes being checked
	runChecks   sync.Map                   // node id -> when checkRuns last did its work
	heldUnknown map[string]map[string]bool // sandboxes without a record already logged, by node
	lostPlaces  chan struct{}              // see lostAtOnce

	// The wakes ahead under way on this replica (wake.go), by node, sandbox
	// and kind: clients that ask many times at once get one.
	waking sync.Map

	// Suspended owners (suspension.go): what to cut, and the nodes being told.
	conns     openConns
	ownerKick chan struct{}
	settling  sync.Map
	openReqs  openRequests // guards.go
	traffic   traffic      // ratelimit_traffic.go
	// rolling: the nodes that are getting new values of secrets, "" for
	// matchLoop.
	rolling sync.Map

	// What each node last said that its hibernated sandboxes take (nodes.go).
	storedMu sync.Mutex
	stored   map[string]storedNote

	llms llmsPage

	stop      chan struct{}
	closeOnce sync.Once

	browsers browserSessions // browser_token.go
}

type ctxKey int

const (
	callerKey ctxKey = iota
)

// New builds a gateway and starts its background work. It fails, before it
// starts anything, for a rate limit that CheckRateLimit refuses and for a
// network relay that can't work.
func New(cfg Config) (*Server, error) {
	if err := CheckRateLimit(cfg.RateLimit, cfg.RateBurst); err != nil {
		return nil, err
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.DefaultTemplate == "" {
		cfg.DefaultTemplate = "base"
	}
	if cfg.Domain == "" {
		cfg.Domain = "localhost"
	}
	if cfg.TunnelKeyCheck <= 0 {
		cfg.TunnelKeyCheck = 30 * time.Second
	}
	if cfg.OwnerCheck <= 0 {
		cfg.OwnerCheck = ownerCheck
	}
	if cfg.MoveCheck <= 0 {
		cfg.MoveCheck = moveEvery
	}
	if cfg.QueuePoll <= 0 {
		cfg.QueuePoll = queuePoll
	}
	if cfg.EventRetention <= 0 {
		cfg.EventRetention = defaultEventRetention
	}
	if cfg.ReaperInterval == 0 {
		cfg.ReaperInterval = 30 * time.Second
	}
	secret := cfg.PreviewSecret
	if secret == "" {
		b := make([]byte, 32)
		rand.Read(b)
		secret = hex.EncodeToString(b)
	}
	s := &Server{
		cfg:           cfg,
		log:           cfg.Logger,
		nodes:         newRegistry(),
		mux:           http.NewServeMux(),
		admin:         http.NewServeMux(),
		previewSecret: secret,
		stop:          make(chan struct{}),
		routesKnown:   map[string]bool{},
		lastRoutes:    map[string]int{},
		relayConns:    map[string]*nodeConn{},
		relayPeers:    map[string]*relayPeer{},
		pendingPlain:  map[string]pendingPlainToken{},
		heldChecks:    map[string]bool{},
		heldUnknown:   map[string]map[string]bool{},
		lostPlaces:    make(chan struct{}, lostPlacesOf(cfg.Store)),
		eventState:    eventState{missed: map[string]map[string]missedState{}},
		ownerKick:     make(chan struct{}, 1),
		stored:        map[string]storedNote{},
		keeperGone:    make(chan struct{}),
		leaseGone:     make(chan struct{}),
		movedOn:       make(chan struct{}),
	}
	s.handover.leaving = make(chan struct{})
	if cfg.PolicyKey == "" {
		cfg.PolicyKey = randomToken("")
	} else {
		s.snapshotKeyKey = derivedKey(cfg.PolicyKey, snapshotKeyLabel)
	}
	s.authKey = derivedKey(cfg.PolicyKey, authKeyLabel)
	s.policyKey, s.secretKey = derivedKey(cfg.PolicyKey, policyKeyLabel), derivedKey(cfg.PolicyKey, secretKeyLabel)
	s.streamKey = derivedKey(s.previewSecret, streamKeyLabel)
	s.runKey = derivedKey(cfg.PolicyKey, runKeyLabel)
	s.mcpClientKey = derivedKey(s.previewSecret, mcpClientKeyLabel)
	s.webhookKey = derivedKey(cfg.PolicyKey, webhookKeyLabel)
	s.queueKick = make(chan struct{}, 1)
	s.browsers.kick = make(chan struct{}, 1)
	s.hookKick, s.hookClient = make(chan struct{}, 1), newWebhookClient(cfg.WebhooksAnywhere)
	s.hookStore = make(chan struct{}, webhookAtStore)
	s.nodeTokenTTL = cfg.NodeTokenTTL
	s.heartbeatInterval = cfg.HeartbeatInterval
	if s.heartbeatInterval <= 0 {
		s.heartbeatInterval = heartbeatInterval
	}
	if cfg.HA {
		if err := s.setupRelay(); err != nil {
			return nil, err
		}
	}
	s.baseCtx, s.baseCancel = context.WithCancel(context.Background())
	s.loopCtx, s.loopCancel = context.WithCancel(s.baseCtx)
	s.keepCtx, s.keepCancel = context.WithCancel(s.baseCtx)
	if cfg.RateLimit > 0 {
		s.limiter = newRateLimiter(cfg.RateLimit, cfg.RateBurst)
		if cfg.HA {
			if rl, ok := cfg.Store.(store.RateLimitStore); ok {
				s.rateStore = rl
				s.rateWindow, s.rateLimit = s.limiter.window()
			}
		}
	}
	if cfg.HA {
		rs, ok1 := cfg.Store.(store.ReplicaStore)
		ls, ok2 := cfg.Store.(store.LeaseStore)
		rts, ok3 := cfg.Store.(store.NodeRouteStore)
		if ok1 && ok2 && ok3 {
			s.ha = true
			s.replicaStore, s.leaseStore, s.routeStore = rs, ls, rts
		} else {
			s.log.Error("ha: store does not support replicas/leases/routes; HA disabled")
		}
	}
	s.traffic.base, s.traffic.st, s.traffic.log = func() context.Context { return s.baseCtx }, cfg.Store, s.log
	s.openReqs.base, s.openReqs.warn = func() context.Context { return s.baseCtx }, s.log.Warn
	if s.ha {
		s.openReqs.tell = func(ctx context.Context, owner string, n, most int) (bool, error) {
			return s.cfg.Store.SetRequests(ctx, owner, s.replicaID, n, most, time.Now().UTC().Add(-replicaTTL))
		}
	}
	s.seedTemplates()
	s.routes()
	if !cfg.Standby {
		s.Start()
	}
	return s, nil
}

// Start starts what the gateway does by itself. New does it, except with
// Config.Standby.
func (s *Server) Start() {
	cfg := s.cfg
	go s.nodeSyncLoop()
	if cfg.Store != nil {
		go s.trafficLoop()
		s.wg.Add(4)
		go func() {
			defer s.wg.Done()
			s.queueLoop()
		}()
		go func() {
			defer s.wg.Done()
			s.moveLoop()
		}()
		go func() {
			defer s.wg.Done()
			s.webhookLoop()
		}()
		go func() {
			defer s.wg.Done()
			s.ownerLoop()
		}()
	}
	if cfg.Store != nil && len(cfg.BrowserOrigins) > 0 {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.browserLoop()
		}()
	}
	if s.ha {
		s.startCluster()
	} else if cfg.ReaperInterval > 0 {
		go s.reapLoop()
	}
}

// Close stops the background loops, releases HA leases and replica state,
// and drops node connections.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		if s.stop != nil {
			close(s.stop)
		}
		if s.baseCancel != nil {
			s.baseCancel()
		}
		if s.ha {
			s.stopCluster()
		} else {
			s.wg.Wait() // queueLoop, moveLoop, webhookLoop and ownerLoop, which baseCancel ends
		}
		s.nodes.closeAll()
	})
}

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": version.Version})
	})

	// Like /healthz, without a key.
	m.HandleFunc("GET /readyz", s.handleReady)
	m.HandleFunc("GET /llms.txt", s.handleLLMs)
	m.HandleFunc("GET /.well-known/safepit", s.handleDiscovery)

	// Node-facing (authenticated by join token / node token).
	m.HandleFunc("POST /internal/v1/nodes/register", s.handleRegister)
	m.HandleFunc("POST /internal/v1/nodes/{id}/heartbeat", s.handleHeartbeat)
	m.HandleFunc("GET /internal/v1/nodes/{id}/tunnel", s.handleTunnel)
	m.HandleFunc("POST /internal/v1/nodes/{id}/snapshot-keys", s.handleSnapshotKeys)
	m.HandleFunc("POST /internal/v1/nodes/{id}/sleeps", s.handleSleeps)

	// Public API (API key).
	m.Handle("POST /v1/sandboxes", s.authed(s.idempotent(s.handleCreate)))
	m.Handle("GET /v1/sandboxes", s.authed(s.handleList))
	m.Handle("GET /v1/sandboxes/{id}", s.authed(s.handleGet))
	m.Handle("PATCH /v1/sandboxes/{id}", s.authed(s.handleResize))
	m.Handle("DELETE /v1/sandboxes/{id}", s.authed(s.idempotent(s.handleDelete)))
	m.Handle("POST /v1/sandboxes/{id}/pause", s.authed(s.idempotent(s.lifecycle("pause"))))
	m.Handle("POST /v1/sandboxes/{id}/resume", s.authed(s.idempotent(s.lifecycle("resume"))))
	m.Handle("POST /v1/sandboxes/{id}/wake", s.authed(s.handleWake))
	m.Handle("GET /v1/sandboxes/{id}/history", s.authed(s.handleExecHistory))
	m.Handle("GET /v1/sandboxes/{id}/history/{exec}/output", s.authed(s.handleExecOutput))
	m.Handle("PUT /v1/sandboxes/{id}/leases/{lease}", s.authed(s.handlePutLease))
	m.Handle("DELETE /v1/sandboxes/{id}/leases/{lease}", s.authed(s.handleDeleteLease))
	m.Handle("POST /v1/sandboxes/{id}/fork", s.authed(s.idempotent(s.handleFork)))
	m.Handle("POST /v1/sandboxes/{id}/rebuild", s.authed(s.handleRebuild))
	s.snapshotRoutes()
	m.Handle("GET /v1/sandboxes/{id}/egress", s.authed(s.handleGetEgress))
	m.Handle("PUT /v1/sandboxes/{id}/egress", s.authed(s.handlePutEgress))
	m.Handle("PATCH /v1/sandboxes/{id}/egress", s.authed(s.handlePatchEgress))
	m.Handle("GET /v1/sandboxes/{id}/egress/blocked", s.authed(s.handleEgressBlocked)) // access.go
	m.Handle("POST /v1/sandboxes/{id}/access-requests", s.authed(s.handleCreateAccessRequest))
	m.Handle("GET /v1/access-requests", s.authed(s.handleListAccessRequests))
	m.Handle("POST /v1/access-requests/{id}/approve", s.authed(s.handleDecideAccess(true)))
	m.Handle("POST /v1/access-requests/{id}/deny", s.authed(s.handleDecideAccess(false)))
	m.Handle("GET /v1/sandboxes/{id}/preview/{port}", s.authed(s.handlePreviewURL))
	m.Handle("POST /v1/sandboxes/{id}/mcp-token", s.authed(s.handleMCPToken))
	m.Handle("GET /v1/sandboxes/{id}/desktop/status", s.authed(s.guestDesktop("status")))
	m.Handle("GET /v1/sandboxes/{id}/desktop/screenshot", s.authed(s.guestDesktop("screenshot")))
	m.Handle("POST /v1/sandboxes/{id}/desktop/start", s.authed(s.guestDesktop("start")))
	m.Handle("POST /v1/sandboxes/{id}/desktop/stop", s.authed(s.guestDesktop("stop")))
	m.Handle("POST /v1/sandboxes/{id}/desktop/action", s.authed(s.guestDesktop("action")))
	m.Handle("POST /v1/sandboxes/{id}/desktop/stream", s.authed(s.handleDesktopStream))
	m.Handle("DELETE /v1/sandboxes/{id}/desktop/stream", s.authed(s.handleRevokeStream))
	m.Handle("GET /v1/secrets", s.authed(s.handleListSecrets))
	m.Handle("PUT /v1/sandboxes/{id}/agent-auth", s.authed(s.handleSetAgentAuth)) // agent_accounts.go
	m.Handle("GET /v1/agent-accounts", s.authed(s.handleListAgentAccounts))
	m.Handle("GET /v1/auth-profiles", s.authed(s.handleListAuthProfiles))
	m.Handle("PUT /v1/auth-profiles/{agent}", s.authed(s.handlePutAuthProfile))
	m.Handle("DELETE /v1/auth-profiles/{agent}", s.authed(s.handleDeleteAuthProfile))
	m.Handle("POST /v1/auth-profiles/{agent}/login-sandbox", s.authed(s.handleAuthLogin))
	m.Handle("POST /v1/auth-profiles/{agent}/commit", s.authed(s.handleAuthCommit))

	s.webhookRoutes()
	s.adminRoutes()
	s.discoverRoutes()

	// Guest passthrough: the public path mirrors the guest-agent's.
	m.Handle("POST /v1/sandboxes/{id}/exec", s.authed(s.guest("/v1/exec")))
	m.Handle("GET /v1/sandboxes/{id}/pty", s.orBrowser(proto.BrowserTerminal, s.handlePTY)) // browser_token.go
	m.Handle("GET /v1/sandboxes/{id}/tunnel/{port}", s.authed(s.handleTCPTunnel))
	m.Handle("GET /v1/sandboxes/{id}/status", s.authed(s.guest("/v1/status")))
	m.Handle("GET /v1/sandboxes/{id}/files", s.orBrowser(proto.BrowserReadFile, s.guest("/v1/files")))
	m.Handle("PUT /v1/sandboxes/{id}/files", s.orBrowser(proto.BrowserWriteFile, s.guest("/v1/files")))
	m.Handle("DELETE /v1/sandboxes/{id}/files", s.authed(s.guest("/v1/files")))
	m.Handle("GET /v1/sandboxes/{id}/files/list", s.authed(s.guest("/v1/files/list")))
	m.Handle("POST /v1/sandboxes/{id}/files/archive", s.authed(s.guest("/v1/files/archive")))
	m.Handle("PUT /v1/sandboxes/{id}/files/archive", s.authed(s.guest("/v1/files/archive")))
	m.Handle("GET /v1/sandboxes/{id}/procs", s.authed(s.guest("/v1/procs")))
	m.Handle("POST /v1/sandboxes/{id}/procs/{pid}/kill", s.authed(s.guestProc("/kill")))
	m.Handle("GET /v1/sandboxes/{id}/procs/{pid}/log", s.authed(s.guestProc("/log")))

	// MCP (Streamable HTTP, JSON responses).
	m.Handle("POST /mcp", s.mcpRoute(false, s.handleGlobalMCP))
	m.Handle("GET /mcp", s.mcpRoute(false, s.mcpNoStream))
	m.Handle("DELETE /mcp", s.mcpRoute(false, s.mcpNoStream))
	m.Handle("POST /mcp/{id}", s.mcpRoute(true, s.handleMCP))
	m.Handle("GET /mcp/{id}", s.mcpRoute(true, s.mcpNoStream))
	m.Handle("DELETE /mcp/{id}", s.mcpRoute(true, s.mcpNoStream))
}

// KeepAlive is how long a client may keep a connection it doesn't use, as the
// gateway tells it. Without it fetch in Node closes one after 4 s, and an agent
// thinks longer than that between two calls. It is below the 60 s after which
// many load balancers close theirs: a request sent in that moment is lost.
const KeepAlive = 50 * time.Second

var keepAliveHeader = fmt.Sprintf("timeout=%d", int(KeepAlive.Seconds()))

// Handler is the gateway's HTTP handler: preview hosts first, then the API.
func (s *Server) Handler() http.Handler {
	api := s.nodeCall(s.routed(s.mux))
	return s.traced(s.counted(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		port, id, preview := s.parsePreviewHost(r.Host)
		done, ok := s.admit(w, r, preview)
		if !ok {
			return
		}
		defer done()
		defer s.opened(r, preview, port)()
		s.lastAnswer(w, r)
		if preview {
			if span := telemetry.SpanFrom(r.Context()); span != nil {
				span.SetName("preview " + telemetry.Method(r.Method))
				span.Set(telemetry.String("safepit.sandbox.id", id), telemetry.Int("safepit.port", port))
			}
			if port == proto.DesktopPort && strings.HasPrefix(r.URL.EscapedPath(), streamPath) {
				s.serveStream(w, r, id)
				return
			}
			s.servePreview(w, r, id, port)
			return
		}
		if r.ProtoMajor == 1 { // HTTP/2 forbids the header
			w.Header().Set("Keep-Alive", keepAliveHeader)
		}
		if !storableText(r.URL.Path) {
			s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "the path must be UTF-8 text without NUL"})
			return
		}
		if r.ProtoMajor != 1 {
			// Only previews are offered HTTP/2, but a browser may use their connection
			// for every host its certificate and address fit. The API is not for it:
			// tunnels and WebSockets need HTTP/1.1. On 421 the browser asks again on a
			// connection of its own.
			s.writeErr(w, r, &apiError{code: http.StatusMisdirectedRequest, msg: "this HTTP/2 connection is only for previews; use another one, with HTTP/1.1"})
			return
		}
		api.ServeHTTP(w, r)
	})))
}

// storableText reports whether every store can keep the strings: Postgres
// refuses NUL and invalid UTF-8.
func storableText(ss ...string) bool {
	for _, s := range ss {
		if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
			return false
		}
	}
	return true
}

func checkMetadata(m map[string]string) error {
	for k, v := range m {
		if !storableText(k, v) {
			return &apiError{code: http.StatusBadRequest, msg: "metadata must be text without NUL"}
		}
	}
	return nil
}

// ---- auth ----

// CreateAPIKey mints a key for owner and returns it (shown once).
func (s *Server) CreateAPIKey(ctx context.Context, ownerID, name string) (string, error) {
	key, shown := NewAPIKey(s.cfg.Region)
	err := s.cfg.Store.CreateAPIKey(ctx, store.APIKey{
		ID:      newID("key"),
		OwnerID: ownerID,
		Name:    name,
		Hash:    store.HashKey(key),
		Prefix:  shown,
	})
	return key, err
}

// authed lets in requests with an API key. A token bound to one sandbox opens
// only the routes made with authedFor.
func (s *Server) authed(h http.HandlerFunc) http.Handler {
	return s.authedFor(false, func(w http.ResponseWriter, r *http.Request) {
		s.used(r)
		if isLogin(r) {
			s.active(r, proto.KeyActivity{Type: proto.ActivityLogin, OK: true})
		}
		h(w, r)
	})
}

// authedFor is authed; with bound, also for the tokens of one sandbox. The
// handler has to go through mayUse, and to call used.
func (s *Server) authedFor(bound bool, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if callerOf(r).admin != "" { // AdminHandler let it in
			h(w, r)
			return
		}
		key := requestKey(r)
		if key == "" {
			s.writeErr(w, r, &apiError{code: http.StatusUnauthorized, msg: "missing API key"})
			return
		}
		k, err := s.cfg.Store.LookupAPIKey(r.Context(), store.HashKey(key))
		parent := k
		if err == nil {
			parent, err = s.actsFor(r.Context(), k)
		}
		if errors.Is(err, store.ErrNotFound) {
			s.writeErr(w, r, s.notHere(key, "API key", &apiError{code: http.StatusUnauthorized, msg: "invalid API key"}))
			return
		}
		if err != nil {
			s.writeErr(w, r, s.storeErr(err))
			return
		}
		if s.cfg.HA && s.rateStore != nil && s.rateLimit > 0 {
			ok, retry, err := s.rateStore.AllowRate(r.Context(), parent.Hash, time.Now(), s.rateWindow, s.rateLimit)
			if err != nil {
				s.writeErr(w, r, s.storeErr(err))
				return
			}
			if !ok {
				w.Header().Set("Retry-After", strconv.Itoa(retry))
				s.writeErr(w, r, &apiError{code: http.StatusTooManyRequests, msg: "rate limit exceeded for API key"})
				return
			}
		} else if s.limiter != nil {
			if ok, retry := s.limiter.allow(parent.Hash, time.Now()); !ok {
				w.Header().Set("Retry-After", strconv.Itoa(retry))
				s.writeErr(w, r, &apiError{code: http.StatusTooManyRequests, msg: "rate limit exceeded for API key"})
				return
			}
		}
		c, err := newCaller(k, parent)
		if err != nil {
			s.log.Error("API key refused: its policy can't be read", "key", parent.ID, "err", err)
			s.writeErr(w, r, &apiError{code: http.StatusForbidden, msg: "the policy of this API key can't be read; whoever runs the server has to set it again"})
			return
		}
		c.client = clientOf(r.UserAgent())
		if c.sandboxID != "" && !bound {
			s.writeErr(w, r, &apiError{code: http.StatusForbidden, msg: "this token works only on the MCP endpoint of its sandbox"})
			return
		}
		identify(r.Context(), c)
		if sus := c.suspension(); sus != nil && r.Pattern != "GET /v1/me" {
			s.writeErr(w, r, suspendedErr(sus))
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), callerKey, c)))
	})
}

// requestKey is the API key a request came with.
func requestKey(r *http.Request) string {
	key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		key = r.Header.Get("X-API-Key")
	}
	return key
}

// loadSandbox is findSandbox for the {id} in the path.
func (s *Server) loadSandbox(r *http.Request) (store.Sandbox, *nodeConn, error) {
	return s.findSandbox(r.Context(), callerOf(r), r.PathValue("id"))
}

// ---- sandboxes ----

// codingAgentTemplate is templates/coding-agent. An agent with a build or a
// database beside it doesn't fit in the size of base.
var codingAgentTemplate = store.Template{ID: "coding-agent", Name: "coding-agent", VCPUs: 2, MemoryMiB: 2048}

// isDesktop: who opens the preview of such a sandbox controls it.
func isDesktop(template string) bool {
	return template == desktopTemplate.ID || template == t3osTemplate.ID
}

// desktopTemplate is templates/desktop: a browser and an editor beside what
// coding-agent has. Whoever opens its preview controls it (see create).
var desktopTemplate = store.Template{ID: "desktop", Name: "desktop", VCPUs: 4, MemoryMiB: 8192}

// dockerTemplate is templates/docker: images and builds need room.
var dockerTemplate = store.Template{ID: "docker", Name: "docker", VCPUs: 2, MemoryMiB: 4096}

// runnerTemplate is templates/github-runner: one job of GitHub Actions, with
// Docker, in the size of the machines that GitHub gives private repositories.
var runnerTemplate = store.Template{ID: "github-runner", Name: "github-runner", VCPUs: 2, MemoryMiB: 8192}

// naviTemplate is templates/navi: a Navi runner with coding agents, Docker,
// Chrome and the toolchains beside it. It is not the coding-agent template's
// size either.
var naviTemplate = store.Template{ID: "navi", Name: "navi", VCPUs: 4, MemoryMiB: 8192}

// t3osTemplate is templates/t3os: the tools of t3os with a screen that agents
// drive. As with desktop, whoever opens its preview controls it.
var t3osTemplate = store.Template{ID: "t3os", Name: "t3os", VCPUs: 4, MemoryMiB: 8192}

// templateDiskMiB is the disk of the templates that need more than the default.
var templateDiskMiB = map[string]int{
	desktopTemplate.ID: 20480,
	dockerTemplate.ID:  20480,
	naviTemplate.ID:    40960,
	runnerTemplate.ID:  40960,
	t3osTemplate.ID:    20480,
}

// seedTemplates inserts the default template (base) and those named above at
// gateway start where they don't exist, never overwriting an operator's row. The gateway
// can't see which images the nodes have: a create without one fails there.
func (s *Server) seedTemplates() {
	if s.cfg.Store == nil {
		return
	}
	named := []store.Template{codingAgentTemplate, desktopTemplate, dockerTemplate, naviTemplate, runnerTemplate, t3osTemplate}
	id := s.cfg.DefaultTemplate
	if !slices.ContainsFunc(named, func(t store.Template) bool { return t.ID == id }) {
		s.seedTemplate(store.Template{ID: id, Name: id, VCPUs: proto.DefaultVCPUs, MemoryMiB: proto.DefaultMemoryMiB})
	}
	for _, t := range named {
		s.seedTemplate(t)
	}
}

func (s *Server) seedTemplate(t store.Template) {
	ctx, id := context.Background(), t.ID
	var err error
	if st, ok := s.cfg.Store.(interface {
		CreateTemplateIfAbsent(context.Context, store.Template) error
	}); ok {
		err = st.CreateTemplateIfAbsent(ctx, t)
	} else if _, gerr := s.cfg.Store.GetTemplate(ctx, id); errors.Is(gerr, store.ErrNotFound) {
		err = s.cfg.Store.UpsertTemplate(ctx, t)
	} else {
		err = gerr
	}
	if err != nil {
		s.log.ErrorContext(ctx, "seed template failed", "template", id, "err", err)
	}
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), createTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	var req proto.CreateSandboxRequest
	if err := decodeBody(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	sb, err := s.create(ctx, callerOf(r), req)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, callerOf(r).show(sb))
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	page, paged, err := pageOf(r.URL.Query())
	var list []store.Sandbox
	var next string
	switch {
	case err != nil:
	case paged:
		list, next, err = s.sandboxPage(r.Context(), callerOf(r), page)
	default:
		list, err = s.listAll(r.Context(), callerOf(r))
		list = slices.DeleteFunc(list, func(sb store.Sandbox) bool { return !sb.HasMetadata(page.Metadata) })
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if next != "" {
		w.Header().Set(proto.HeaderNextCursor, next)
	}
	out := make([]proto.Sandbox, 0, len(list))
	for _, sb := range list {
		out = append(out, callerOf(r).show(sb))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	sb, nc, err := s.loadSandbox(r)
	// Between two looks it may get its place, start, or go back into the queue.
	for try := 0; isQueued(err) && try < 5; try++ {
		if sb.ID == "" {
			var qerr error
			if sb, qerr = s.findQueued(r.Context(), callerOf(r), r.PathValue("id")); qerr != nil {
				sb, nc, err = s.loadSandbox(r)
				continue
			}
		}
		writeJSON(w, http.StatusOK, callerOf(r).show(sb)) // it waits, or its node is making it
		return
	}
	if err != nil {
		if ae, ok := err.(*apiError); ok && sb.ID != "" && (ae.code == http.StatusServiceUnavailable || sb.State == proto.StateLost) {
			out := callerOf(r).show(sb) // stale but useful, or lost
			out.Usage = s.usageOfSandbox(r.Context(), sb)
			writeJSON(w, http.StatusOK, out)
			return
		}
		s.writeErr(w, r, err)
		return
	}
	var ns proto.NodeSandbox
	nc.look()
	if nc.gone() {
		// What is on record is all there is, as after a wait for a tunnel.
	} else if err := nc.do(r.Context(), http.MethodGet, "/internal/v1/sandboxes/"+sb.ID, nil, &ns); err == nil {
		if ns.State != sb.State {
			// The node auto-pauses / hibernates on its own. A sandbox that it can't
			// use keeps its state on record, see NodeSandbox.StateReason.
			if sb.State = ns.State; ns.StateReason == "" {
				s.cfg.Store.UpdateSandbox(r.Context(), sb)
			}
		}
		s.noteSize(r.Context(), &sb, ns.Size)
	}
	out := withNode(callerOf(r), sb, ns)
	out.Usage = s.usageOfSandbox(r.Context(), sb)
	writeJSON(w, http.StatusOK, out)
}

// handleRebuild starts a rebuild on the sandbox's node, which goes on without
// the client: a GET of the sandbox tells how it goes.
func (s *Server) handleRebuild(w http.ResponseWriter, r *http.Request) {
	var req proto.RebuildRequest
	if r.ContentLength != 0 {
		if err := decodeBody(r, &req); err != nil {
			s.writeErr(w, r, err)
			return
		}
	}
	sb, nc, err := s.loadSandbox(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if err := refuseWhileRun(sb); err != nil {
		s.writeErr(w, r, err)
		return
	}
	if err := s.awake(r.Context(), callerOf(r).own, nc, sb); err != nil {
		s.writeErr(w, r, err)
		return
	}
	if _, err := s.fits(r.Context(), callerOf(r), sb, nc, true); err != nil {
		s.writeErr(w, r, err)
		return
	}
	var ns proto.NodeSandbox
	err = nc.do(r.Context(), http.MethodPost, "/internal/v1/sandboxes/"+sb.ID+"/rebuild", req, &ns)
	if err = olderNode(err, nc, "rebuild"); err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.usage(r.Context(), sb, "rebuild")
	writeJSON(w, http.StatusAccepted, withNode(callerOf(r), sb, ns))
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.remove(r.Context(), callerOf(r), r.PathValue("id")); err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) lifecycle(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sb, nc, err := s.loadSandbox(r)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if op == "resume" {
			if err := s.awake(r.Context(), callerOf(r).own, nc, sb); err != nil {
				s.writeErr(w, r, err)
				return
			}
		}
		var ns proto.NodeSandbox
		if err := nc.do(r.Context(), http.MethodPost, "/internal/v1/sandboxes/"+sb.ID+"/"+op, nil, &ns); err != nil {
			s.writeErr(w, r, err)
			return
		}
		sb.State = ns.State
		s.recordState(r.Context(), sb, sb, op)
		out := callerOf(r).show(sb)
		out.PauseReason = ns.PauseReason
		writeJSON(w, http.StatusOK, out)
	}
}

func (s *Server) handleFork(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), createTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	sb, nc, err := s.loadSandbox(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	var req proto.ForkRequest
	if r.ContentLength != 0 {
		if err := decodeBody(r, &req); err != nil {
			s.writeErr(w, r, err)
			return
		}
	}
	if err := checkForks(req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	if req.Count > 0 {
		s.handleForks(w, r, sb, nc, req)
		return
	}
	child, err := s.fork(ctx, callerOf(r), sb, nc, req)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, callerOf(r).show(child))
}

func (s *Server) handlePreviewURL(w http.ResponseWriter, r *http.Request) {
	sb, _, err := s.loadSandbox(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port <= 0 || port > 65535 {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "bad port"})
		return
	}
	if err := checkPreviewPort(port); err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": s.previewURLFor(r, sb, port)})
}

// PreviewURL is the public URL of a port inside a sandbox.
func (s *Server) PreviewURL(id string, port int) string {
	scheme, suffix := "https", ""
	if u, err := url.Parse(s.cfg.PublicURL); err == nil && u.Host != "" {
		scheme = u.Scheme
		if p := u.Port(); p != "" && !((scheme == "http" && p == "80") || (scheme == "https" && p == "443")) {
			suffix = ":" + p
		}
	}
	return fmt.Sprintf("%s://%d-%s.safepit.%s%s/", scheme, port, id, s.cfg.Domain, suffix)
}

func (s *Server) usage(ctx context.Context, sb store.Sandbox, kind string) {
	s.usageOf(ctx, sb, kind, 0)
}

// usageOf writes a usage event. What it counts has already happened, so it is
// written even if the client has left, and an event that cannot be written now
// is written later and does not fail the request.
func (s *Server) usageOf(ctx context.Context, sb store.Sandbox, kind string, quantity int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageTimeout)
	defer cancel()
	ev := store.UsageEvent{SandboxID: sb.ID, OwnerID: sb.OwnerID, Kind: kind, Quantity: quantity, At: time.Now().UTC()}
	if err := s.cfg.Store.AppendUsage(ctx, ev); err != nil {
		s.log.ErrorContext(ctx, "usage event not recorded, will retry", "sandbox", sb.ID, "owner", sb.OwnerID, "kind", kind, "quantity", quantity, "err", err)
		s.later("a usage event", sb.ID, func(ctx context.Context) error { return s.cfg.Store.AppendUsageAgain(ctx, ev) })
	}
}

// ---- guest passthrough ----

func (s *Server) guest(guestPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sb, nc, err := s.loadSandbox(r)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if like, ok := guestBodies[guestPath]; ok {
			if err := checkBody(r, like); err != nil {
				s.writeErr(w, r, err)
				return
			}
		}
		done, err := s.use(r.Context(), callerOf(r).own, nc, sb)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		defer done()
		if guestPath == "/v1/exec" {
			s.usage(r.Context(), sb, "exec")
		}
		if r.Method == http.MethodGet || r.Pattern == "POST /v1/sandboxes/{id}/files/archive" { // an exec isn't cut: that would kill the command
			var done func()
			r, done = s.cuttable(r, sb.OwnerID)
			defer done()
		}
		s.proxyEdited(w, r, nc, "/internal/v1/sandboxes/"+sb.ID+"/guest"+guestPath, nil, browserOf(r).fileAnswer())
	}
}

// guestProc is guest for what is under /v1/procs/{pid}.
func (s *Server) guestProc(what string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// PathValue is decoded: only a number may enter the node's path.
		pid, err := strconv.ParseUint(r.PathValue("pid"), 10, 31)
		if err != nil {
			s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "bad pid"})
			return
		}
		s.guest("/v1/procs/"+strconv.FormatUint(pid, 10)+what)(w, r)
	}
}

func (s *Server) proxyToNode(w http.ResponseWriter, r *http.Request, nc *nodeConn, path string, extra http.Header) {
	s.proxyEdited(w, r, nc, path, extra, nil)
}

// proxyEdited is proxyToNode that lets edit, if there is one, change the answer
// or put an *apiError in its place.
func (s *Server) proxyEdited(w http.ResponseWriter, r *http.Request, nc *nodeConn, path string, extra http.Header, edit func(*http.Response) error) {
	base, err := url.Parse(nc.base)
	if err != nil {
		s.writeErr(w, r, &apiError{code: http.StatusBadGateway, msg: "node " + nc.id + " has an unusable url; re-register it"})
		return
	}
	// ReverseProxy refuses such a protocol by itself, but as a failed node.
	if strings.ContainsFunc(r.Header.Get("Upgrade"), func(c rune) bool { return c < ' ' || c > '~' }) {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "bad Upgrade header"})
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = &url.URL{Scheme: base.Scheme, Host: base.Host, Path: path, RawQuery: pr.In.URL.RawQuery}
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-API-Key")
			pr.Out.Header.Del(proto.HeaderPreviewBrowser) // whatever a client sent
			nc.sign(pr.Out)
			for k, vs := range extra {
				pr.Out.Header[k] = vs
			}
			pr.SetXForwarded()
		},
		Transport:     nc.client.Transport,
		FlushInterval: -1,
		BufferPool:    &transport.Buffers,
		ModifyResponse: func(resp *http.Response) error {
			// The guest-agent never answers 401; the app behind a preview may.
			if resp.StatusCode == http.StatusUnauthorized && extra == nil {
				return errNodeRefused
			}
			if edit != nil {
				if err := edit(resp); err != nil {
					return err
				}
			}
			if extra == nil {
				return completeError(r, resp)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if ae := (*apiError)(nil); edit == nil || !errors.As(err, &ae) {
				err = nc.unreachable(err)
			}
			s.writeErr(w, r, err)
		},
	}
	transport.FullDuplex(w)
	rp.ServeHTTP(w, r)
}

// guestClient reaches a sandbox's guest-agent through its node (used by MCP).
func (s *Server) guestClient(ctx context.Context, nc *nodeConn, id string) *guest.Client {
	return &guest.Client{
		Base:   nc.base + "/internal/v1/sandboxes/" + id + "/guest",
		HTTP:   nc.client,
		Header: nc.headers(ctx),
	}
}

// ---- preview ----

// parsePreviewHost recognizes <port>-<id>.safepit.<domain>[:port].
func (s *Server) parsePreviewHost(host string) (int, string, bool) {
	return ParsePreviewHost(host, s.cfg.Domain)
}

// ParsePreviewHost recognizes <port>-<id>.safepit.<domain>[:port].
func ParsePreviewHost(host, domain string) (int, string, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	label, ok := strings.CutSuffix(strings.ToLower(host), ".safepit."+strings.ToLower(domain))
	if !ok || strings.Contains(label, ".") {
		return 0, "", false
	}
	p, id, ok := strings.Cut(label, "-")
	if !ok || id == "" {
		return 0, "", false
	}
	port, err := strconv.Atoi(p)
	// Atoi also takes "+80" and "080": one preview has one name, since cookies
	// and certificates are per host.
	if err != nil || port <= 0 || port > 65535 || strconv.Itoa(port) != p {
		return 0, "", false
	}
	return port, id, true
}

// servePreview forwards a preview request. Public previews rely on the
// unguessable id; the others need a preview token (see previewGate).
func (s *Server) servePreview(w http.ResponseWriter, r *http.Request, id string, port int) {
	// Before the sandbox is looked up: the answer doesn't tell whether it exists.
	if err := checkPreviewPort(port); err != nil {
		s.writeErr(w, r, err)
		return
	}
	sb, err := s.cfg.Store.GetSandbox(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	if err != nil {
		if q, qerr := s.cfg.Store.GetQueued(r.Context(), id); qerr == nil && !q.Placed {
			if s.previewGate(w, r, q.Sandbox, port) {
				s.writeErr(w, r, errQueued)
			}
			return
		}
		s.writeErr(w, r, &apiError{code: http.StatusNotFound, msg: "sandbox not found"})
		return
	}
	if sb, err = s.moveOver(r.Context(), sb); err != nil {
		if s.previewGate(w, r, sb, port) {
			s.writeErr(w, r, err)
		}
		return
	}
	if yes, err := s.starting(r.Context(), sb); yes || err != nil {
		if s.previewGate(w, r, sb, port) {
			s.writeErr(w, r, cmp.Or(err, error(errQueued)))
		}
		return
	}
	if sb.State == proto.StateLost {
		if s.previewGate(w, r, sb, port) {
			s.writeErr(w, r, lostError(sb))
		}
		return
	}
	nc, err := s.resolveNode(r.Context(), sb.NodeID)
	if err != nil {
		s.writeErr(w, r, &apiError{code: http.StatusServiceUnavailable, msg: "node not connected"})
		return
	}
	if !s.previewGate(w, r, sb, port) {
		return
	}
	if err := ownerAsleep(sb); err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.returned(r.Context(), nc, sb)
	if err := s.linkAwake(r.Context(), nc, sb, s.guarded(r.Context(), nc, sb)); err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.current(r.Context(), nc, sb)
	r, done := s.cuttable(r, sb.OwnerID)
	defer done()
	if sb.PreviewAuth == "token" {
		r = withoutPreviewAuth(r)
	}
	// The real path goes in a header. The URL keeps a clean copy, for a node
	// that doesn't know the header yet.
	clean := path.Clean("/" + r.URL.Path)
	if clean != "/" && strings.HasSuffix(r.URL.Path, "/") {
		clean += "/"
	}
	extra := http.Header{proto.HeaderPreviewPath: {r.URL.EscapedPath()}}
	if manyAtOnce(r) {
		// Not the address: a node from before the header passes it on to the app.
		extra[proto.HeaderPreviewBrowser] = []string{strconv.FormatUint(maphash.String(browserSeed, r.RemoteAddr), 36)}
	}
	s.proxyToNode(w, r, nc, previewPath(sb.ID, port, clean), extra)
}

// previewPath is where a node serves a port of a sandbox.
func previewPath(id string, port int, path string) string {
	return "/internal/v1/sandboxes/" + id + "/preview/" + strconv.Itoa(port) + path
}

// ---- helpers ----

type apiError struct {
	code       int
	msg        string
	retryAfter int    // Retry-After in seconds, sent when positive
	kind       string // the code in the body, "" = that of the status
	limit      *proto.ErrorLimit
	retry      bool   // sending it again may work; for 429, 502 and 503 it is known
	url        string // where to do something about it
	region     string // of the key, with proto.CodeWrongRegion
}

func (e *apiError) Error() string { return e.msg }

// storeErr turns a failed store lookup into a 503, so that callers retry
// instead of taking it for a bad key or a missing record. The cause is logged,
// not sent: it can describe the database, and some callers are anonymous.
func (s *Server) storeErr(err error) error {
	if !errors.Is(err, context.Canceled) {
		s.log.Error("store lookup failed", "err", err)
	}
	return &apiError{code: http.StatusServiceUnavailable, msg: "store unavailable, try again"}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// internalError logs err and returns what the client gets instead: the
// reference to find it by. The path is logged without the query, which can
// hold a preview token.
func (s *Server) internalError(r *http.Request, err error) error {
	if errors.Is(err, context.Canceled) { // the client left
		return errors.New("internal error")
	}
	ref := randomToken("")[:12]
	s.log.ErrorContext(r.Context(), "request failed", "ref", ref, "method", r.Method, "path", r.URL.Path, "err", err)
	return fmt.Errorf("internal error (ref %s)", ref)
}

// writeErr answers with err's status and message.
func (s *Server) writeErr(w http.ResponseWriter, r *http.Request, err error) {
	ownAnswer(w)
	var ae *apiError
	if errors.As(err, &ae) && ae.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(ae.retryAfter))
	}
	code, err := s.errorAnswer(r, err)
	d := proto.ErrorDetail{Message: err.Error()}
	if ae != nil {
		d.Code, d.Retryable, d.Limit, d.URL, d.Region = ae.kind, ae.retry, ae.limit, ae.url, ae.region
	}
	if errors.Is(err, store.ErrQuotaExceeded) {
		d.Code = proto.CodeQuotaExceeded
	}
	s.cfg.Metrics.Failed(code, d.Code)
	if span := telemetry.SpanFrom(r.Context()); span != nil && code >= 400 {
		kind := cmp.Or(d.Code, http.StatusText(code))
		span.Set(telemetry.String("error.type", kind))
		if code >= 500 {
			span.SetStatus(true, d.Message) // what the client is told, which names no secret
		}
	}
	if _, _, preview := s.parsePreviewHost(r.Host); preview {
		writeJSON(w, code, proto.Error{Error: d.Message}) // for a browser, not for a client of the API
		return
	}
	writeJSON(w, code, errorBody(r, detail(r, code, w.Header(), d)))
}

// errorAnswer returns the status of err and the error to show for it. One nobody
// gave a status to is an internal one: its text stays in the log.
func (s *Server) errorAnswer(r *http.Request, err error) (int, error) {
	code := http.StatusInternalServerError
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		code = ae.code
	case errors.Is(err, store.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, store.ErrConflict):
		code = http.StatusConflict
	case errors.Is(err, ErrNoCapacity):
		code = http.StatusServiceUnavailable
	case errors.Is(err, store.ErrQuotaExceeded):
		code = http.StatusTooManyRequests
	case errors.Is(err, errNoTunnel): // nothing was sent: safe to try again
		code = http.StatusServiceUnavailable
	case errors.Is(err, errNodeUnreachable):
		code = http.StatusBadGateway
	default:
		err = s.internalError(r, err)
	}
	return code, err
}

// decodeLenient reads the body of a request of a node: it may be of another
// version, with fields that this one doesn't know. See decodeBody for clients.
func decodeLenient(r *http.Request, v any) error {
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBody)).Decode(v); err != nil && err != io.EOF {
		if tooLarge := bodyTooLarge(err); tooLarge != nil {
			return tooLarge
		}
		return &apiError{code: http.StatusBadRequest, msg: "bad json: " + err.Error()}
	}
	return nil
}

// bodyTooLarge returns the 413 answer when err is a request body over its
// limit, nil otherwise.
func bodyTooLarge(err error) error {
	var e *http.MaxBytesError
	if errors.As(err, &e) {
		return &apiError{code: http.StatusRequestEntityTooLarge, msg: fmt.Sprintf("request body is over the %d MiB limit", e.Limit>>20)}
	}
	return nil
}

// show is sb as c gets it.
func (c caller) show(sb store.Sandbox) proto.Sandbox {
	out := toProto(sb)
	out.IdleLimits = idleNow(c.limits(), sb)
	if c.policy == nil {
		out.KeyID, out.ParentID, out.Snapshot = sb.APIKeyID, sb.ParentID, sb.FromSnapshot
	}
	return out
}

func toProto(sb store.Sandbox) proto.Sandbox {
	var size *proto.Size
	if sb.VCPUs != 0 {
		size = &proto.Size{VCPUs: sb.VCPUs, MemoryMiB: sb.MemoryMiB, DiskMiB: sb.DiskMiB}
	}
	return proto.Sandbox{
		Size:        size,
		ID:          sb.ID,
		Name:        sb.Name,
		Template:    sb.TemplateID,
		NodeID:      sb.NodeID,
		Runtime:     sb.Runtime,
		State:       sb.State,
		StateReason: sb.StateReason,
		CreatedAt:   sb.CreatedAt,
		UpdatedAt:   sb.UpdatedAt,
		ExpiresAt:   sb.ExpiresAt,
		PreviewAuth: sb.PreviewAuth,
		Metadata:    sb.Metadata,
		AgentAuth:   authAgents(sb),

		AgentAccounts: accountsOf(sb),
		IdleLimits:    idleLimits(sb),
		Run:           runOf(sb),
		Queue:         queueOf(sb),
	}
}

func queueOf(sb store.Sandbox) *proto.SandboxQueue {
	if sb.Queue == nil {
		return nil
	}
	return &proto.SandboxQueue{Position: sb.Queue.Position, ExpiresAt: sb.Queue.ExpiresAt.UTC()}
}

var idEnc = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// newID returns prefix + 16 DNS-safe chars (no '-', so preview hosts parse).
func newID(prefix string) string {
	b := make([]byte, 10)
	rand.Read(b)
	return prefix + idEnc.EncodeToString(b)
}

func randomToken(prefix string) string { return NewToken(prefix, "") }

// Package node is safepitd: the per-host daemon that owns a Runtime, runs one
// egress proxy per sandbox, auto-pauses idle sandboxes and serves the
// internal API the gateway calls (directly, or through the outbound tunnel
// opened by `sp join`).
package node

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/openset"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/telemetry"
	"github.com/Danutu89/safepit/internal/transport"
	"github.com/Danutu89/safepit/internal/version"
)

// caCertPath is where the node writes the egress proxy's CA inside sandboxes
// whose policy has credentials or asks for it (see docs/API.md).
const caCertPath = "/etc/safepit/ca.pem"

func interceptEnabled(p *proto.EgressPolicy) bool { return p != nil && p.Intercepts() }

// withPolicyEnv adds to env, which may be nil, what a sandbox with policy p
// needs in it: its proxy's CA, and a placeholder for each secret.
func withPolicyEnv(env map[string]string, p *proto.EgressPolicy) map[string]string {
	if !interceptEnabled(p) {
		return env
	}
	if env == nil {
		env = map[string]string{}
	}
	for _, c := range p.Credentials {
		maps.Copy(env, c.Env)
	}
	env["NODE_EXTRA_CA_CERTS"] = caCertPath
	env["SAFEPIT_CA_CERT"] = caCertPath
	return env
}

// Config configures a node.
type Config struct {
	ID        string
	Runtime   runtime.Runtime
	Snapshots snapshot.SnapshotStore
	Capacity  int
	// Resources is what the operator says about memory, CPUs, disk and network.
	// The zero value counts nothing: see DefaultResources.
	Resources ResourceSettings
	// Labels are for the first time that the node joins, see
	// proto.RegisterNodeRequest.
	Labels proto.NodeLabels
	// IdleTimeout pauses a sandbox with nothing in flight and no background
	// process after this long without either or a call. 0 disables auto-pause.
	IdleTimeout time.Duration
	// HibernateAfter snapshots a paused sandbox to the SnapshotStore and frees
	// its runtime resources. 0 disables hibernation.
	HibernateAfter time.Duration
	// TickInterval is how often the reaper runs (default 1s).
	TickInterval time.Duration
	// SnapshotsShared overrides the shared-store detection (default: the
	// SnapshotStore implements snapshot.SharedReporter and reports true,
	// e.g. S3). Tests sharing a Disk directory set it explicitly.
	SnapshotsShared bool
	// StateDir is where the node keeps what it needs to resume hibernated
	// sandboxes after a restart (see hibernate_store.go). Empty: they end with
	// the node, like the others.
	StateDir string
	// SnapshotsPrivate says that nothing but this node's StateDir knows about
	// the sandboxes in Snapshots: at start, the snapshots of those without a
	// record are deleted.
	SnapshotsPrivate bool
	// TokenPath is where the node persists its node token (0600, atomic,
	// bound to gateway URL + node id); empty disables persistence.
	TokenPath string
	// TokenGrace is how long the previous node token stays accepted for
	// gateway->node calls after a rotation (default 30s).
	TokenGrace time.Duration
	// EgressHostAccess lets sandboxes reach the node itself (loopback), its
	// link and the cloud's metadata service through the egress proxy, when
	// their policy allows it. Always on with the local runtime, whose
	// processes share the node's network anyway.
	EgressHostAccess bool
	// EgressAllowPrivate opens private addresses, but not the node's own, to
	// the sandboxes whose policy leaves block_private out.
	EgressAllowPrivate bool
	// From is set when this node takes the place of one that still runs. Then
	// New deletes nothing, and Own does the rest (handover.go).
	From *Takeover
	// Entry says whether the node may take sandboxes yet, asked each time; nil:
	// always.
	Entry func(cpu string) Entry
	// SharedCPU is for owners with proto.CPUShared; zero is DefaultCPUSettings.
	SharedCPU CPUSettings
	// Metrics counts what the node does; nil doesn't.
	Metrics *metrics.Node
	Logger  *slog.Logger
}

// maxEgressConns bounds the open connections of one sandbox to its proxy.
const maxEgressConns = 1024

// Node is a running safepitd.
type Node struct {
	cfg        Config
	log        *slog.Logger
	token      atomic.Value // string; current token, used on outgoing calls; empty = no auth (dev only)
	prevToken  atomic.Value // string; previous token kept for heartbeat fallback
	tokenGrace time.Duration
	authMu     sync.RWMutex
	authTokens map[string]time.Time // accepted gateway->node tokens -> expiry (zero = current, never expires)

	records *hibernateStore // nil without a StateDir
	meter   *meter

	// retellAfter is the pause between two tries to tell a running guest what
	// it missed: each may take seconds, and requests wait for it.
	retellAfter time.Duration
	openGrace   time.Duration // the constant, but in tests
	moveGrace   time.Duration // likewise

	// forks is where the snapshots for forks on this node go: cfg.Snapshots, or a
	// directory of the node's own when that is a bucket.
	forks   snapshot.SnapshotStore
	workDir string // what the node writes while it imports an image
	imports *imports

	stopScript, packPrefix string // see rebuild.go; other ones in tests

	mu      sync.Mutex
	sbx     map[string]*entry
	closing bool // no new sandboxes, and none is resumed
	ended   map[string]endedSandbox

	open     openset.Set   // drain.go
	leaving  leaving       // drain.go
	sleep    sleepAll      // sleep_all.go
	endedNow chan struct{} // wakes the heartbeat
	rejoin   rejoin        // wakes it too
	moves    moves         // move.go
	keys     sandboxKeys   // snapshot_keys.go
	naps     naps          // hibernate_shared.go
	events   events        // for the webhooks of the gateway
	reaping  chan struct{} // a place for each sandbox the reaper works on
	trimming chan struct{} // a place for each trim that startTrim started
	pages    pageGate

	// See handover.go. While it hands over:
	gate       gate
	beat       sync.Mutex // held for each heartbeat
	leavingFor handingOver
	handedTo   atomic.Pointer[func(kind string, v any) error] // set once it has
	dialing    context.Context                                // for tunnels, heartbeats and events; nil before Join
	stopDials  context.CancelFunc
	// After it took over:
	later   []func()    // for Own
	owned   atomic.Bool // Own was called
	accepts atomic.Bool // Own began: the sandboxes' connections are this process's
	unused  atomic.Pointer[unusedTunnels]
	failed  map[string]string // see Failed
	older   atomic.Pointer[func(kind string, v any)]
	cpus    cpuWatch

	lastResources atomic.Pointer[proto.NodeResources] // see room.go
}

type entry struct {
	op sync.Mutex // serializes lifecycle operations on this sandbox

	id            string
	vmID          atomic.Value // string; see vm
	spec          runtime.Spec // changed only by setSpec, but for its addresses
	sizes         atomic.Pointer[sizes]
	asked         proto.Room                 // what it takes while sizes is nil; set before it has its place
	growing       atomic.Pointer[proto.Room] // see roomToGrow
	waking        atomic.Bool                // see roomToWake
	heldUntil     atomic.Int64               // see hold
	policy        *proto.EgressPolicy
	idle          proto.IdleLimits
	state         stateVar
	lastActive    atomic.Int64
	busyAt        atomic.Int64 // when the reaper last saw it work without a call
	open          atomic.Int64 // proxied requests not over yet; raised with op held
	pausedAt      time.Time
	pausedBy      string              // proto.PausedBy*, "" while it runs or when nobody knows; under op
	shownPausedBy atomic.Value        // string; pausedBy for readers without op
	shownIdle     atomic.Pointer[int] // for proto.NodeSandbox.IdlePauseSec
	cpu           savedCPU            // see shared_cpu.go; under op, as is counted
	counted       cpuCount
	shownCPU      atomic.Pointer[proto.CPULimit]
	burst         atomic.Int32    // the vCPUs that it may use now when that is more than its size, else 0
	suspendedAt   time.Time       // zero unless its owner is suspended, see Suspend; under op
	stored        atomic.Int64    // bytes in the store while it hibernates, 0 when not known yet
	aheadAt       int64           // when WakeAhead woke it, 0 once it was called; under op
	leases        leases          // see leases.go
	history       execHistory     // see exec_history.go
	run           sandboxRun      // see run.go
	guard         proto.NodeGuard // see guard.go; under op
	clock         runClock        // see max_run.go
	conns         openConns       // see max_run.go
	meter         *meter          // see usage.go; nil for the stand-in of a rebuild
	metered       metered         // under meter.mu
	copying       bool            // SnapshotForFork has it run for a moment; under op
	goesOn        bool            // see goOn; under op
	silence       silence
	reverting     revertWatch // see resize_revert.go; under op

	// manifest is the snapshot of a hibernated sandbox, or of a paused one
	// whose hibernation only has the runtime's Destroy left to do.
	manifest *snapshot.Manifest
	// dropping, when set, is closed once what the sandbox was started from is gone
	// from the bucket (dropWhenRead).
	dropping chan struct{}
	// nap is what the gateway has to know of its sleep (hibernate_shared.go).
	nap nap
	// leftover says that the runtime may still have something of a hibernated
	// sandbox, from a resume that failed.
	leftover bool

	// recorded: the hibernation record on disk says all of the above, and
	// another process can resume the sandbox.
	recorded bool
	// carried: it sleeps only because it moves, so its record also has what a
	// running one has: its leases and the CA of its proxy.
	carried bool
	// kept: a record says what another process needs to adopt its running or
	// paused VM (see running_store.go).
	kept bool
	// badRecord is why nobody can use it, while its VM runs (see unusable.go).
	badRecord atomic.Pointer[string]

	// Egress bytes counted by the processes before this one.
	egressIn, egressOut int64

	// guestStale: the guest could not be told its environment, its proxy's CA
	// or the time (see tellGuest). toldAt is when that was last tried.
	guestStale bool
	toldAt     time.Time

	rebuilds atomic.Pointer[rebuild] // the last one, see rebuild.go
	trim     trimState               // see trim.go

	// auth is the session of each agent in agent_auth, as last read. authOut:
	// the guest doesn't have them, or not all (see auth.go).
	auth    map[string]proto.AuthBundle
	authOut bool

	// Set once in newEntry, usable without the lock.
	proxy *egress.Proxy
	// guestRT keeps connections to this sandbox's guest alone: to its agent, and
	// under previewHost to the port for previews. CloseIdleConnections, when the VM
	// pauses, moves, sleeps or ends, closes both kinds.
	guestRT  *http.Transport
	out      *outgoing // see outgoing.go
	guestCli *guest.Client

	proxySrv   *http.Server
	proxyLn    net.Listener
	proxyConns interface{ Open() int }
	olderConns // see handover.go

	// egressAddr is how Spec.EgressAddr tells the runtime where the proxy
	// listens: "tcp:127.0.0.1:port" (local, gVisor) or
	// "unix:<uds_path>_10001" (a runtime implementing EgressBinder).
	egressAddr string
}

// stateVar is a sandbox's state: written with entry.op held, read by anyone,
// so that asking for the state never waits for a long hibernation or restore.
type stateVar struct {
	v     atomic.Value
	moved func(state string) // told of each set
}

func (s *stateVar) set(state string) {
	s.v.Store(state)
	s.moved(state)
}

func (s *stateVar) get() string {
	state, _ := s.v.Load().(string)
	return state
}

// New creates a node.
func New(cfg Config) *Node {
	if cfg.TickInterval == 0 {
		cfg.TickInterval = time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.SharedCPU == (CPUSettings{}) {
		cfg.SharedCPU = DefaultCPUSettings
	}
	n := &Node{
		cpus:  cpuWatch{load: newProcLoad().look},
		meter: newMeter("", cfg.Logger),
		cfg:   cfg, log: cfg.Logger, sbx: map[string]*entry{}, ended: map[string]endedSandbox{},
		tokenGrace: cfg.TokenGrace, authTokens: map[string]time.Time{},
		retellAfter: time.Second, openGrace: openGrace, moveGrace: moveGrace, endedNow: make(chan struct{}, 1), rejoin: newRejoin(), events: events{more: make(chan struct{}, 1)},
		reaping:    make(chan struct{}, reapParallel),
		naps:       naps{kick: make(chan struct{}, 1)},
		trimming:   make(chan struct{}, trimParallel),
		pages:      pageGate{wait: time.Second},
		stopScript: stopScript,
		forks:      cfg.Snapshots, imports: newImports(),
	}
	if n.tokenGrace <= 0 {
		n.tokenGrace = 30 * time.Second
	}
	n.token.Store("")
	n.prevToken.Store("")
	if cfg.StateDir != "" {
		n.records = newHibernateStore(cfg.StateDir)
		if cfg.From != nil {
			n.records.given, n.failed = cfg.From.Lock, map[string]string{}
		}
		n.loadHibernated()
		if n.records.err == nil {
			n.events.open(n.eventsPath(), n.log)
		}
	}
	n.meter.metrics = cfg.Metrics
	n.loadRunning()
	n.findHistories()
	n.findRuns()
	n.findGuards()
	n.findKeys()
	n.prepareWork()
	n.checkTakeover()
	if cfg.From != nil && len(cfg.From.State.Tokens) > 0 {
		n.authTokens = maps.Clone(cfg.From.State.Tokens)
	}
	return n
}

// ID returns the node id.
func (n *Node) ID() string { return n.cfg.ID }

// Runtime is the name of the runtime of the node: firecracker, gvisor or local.
func (n *Node) Runtime() string { return n.cfg.Runtime.Name() }

// cpuTemplate is the runtime's CPU template (Firecracker), empty otherwise.
func (n *Node) cpuTemplate() string {
	if r, ok := n.cfg.Runtime.(interface{ CPUTemplateName() string }); ok {
		return r.CPUTemplateName()
	}
	return ""
}

// snapshotsShared reports whether the node's snapshot store is shared
// between nodes.
func (n *Node) snapshotsShared() bool {
	if n.cfg.SnapshotsShared {
		return true
	}
	if r, ok := n.cfg.Snapshots.(snapshot.SharedReporter); ok {
		return r.Shared()
	}
	return false
}

// SetToken sets the token the gateway must present (X-Safepit-Node-Token) and
// resets the accepted-token set to just this token.
func (n *Node) SetToken(tok string) {
	n.token.Store(tok)
	n.prevToken.Store("")
	n.authMu.Lock()
	n.authTokens = map[string]time.Time{}
	if tok != "" {
		n.authTokens[tok] = time.Time{}
	}
	n.authMu.Unlock()
}

func (n *Node) currentToken() string {
	s, _ := n.token.Load().(string)
	return s
}

func (n *Node) previousToken() string {
	s, _ := n.prevToken.Load().(string)
	return s
}

// installTokens sets the current outgoing token and accepts it plus an
// optional previous token for gateway->node calls during a transition. What was
// accepted before stays so until its time is over: another replica may not have
// heard of the previous one either, when the node changed its process twice
// within a second.
func (n *Node) installTokens(current, previous string) {
	n.token.Store(current)
	n.prevToken.Store(previous)
	now := time.Now()
	n.authMu.Lock()
	defer n.authMu.Unlock()
	for t, exp := range n.authTokens {
		if exp.IsZero() {
			n.authTokens[t] = now.Add(n.tokenGrace)
		} else if !now.Before(exp) {
			delete(n.authTokens, t)
		}
	}
	if previous != "" {
		n.authTokens[previous] = now.Add(n.tokenGrace)
	}
	if current != "" {
		n.authTokens[current] = time.Time{}
	}
}

// rotateToken switches outgoing calls to newTok after it was persisted; the
// old token stays accepted for gateway->node calls until tokenGrace passes.
func (n *Node) rotateToken(newTok string) {
	old := n.currentToken()
	n.token.Store(newTok)
	if old != "" && old != newTok {
		n.prevToken.Store(old)
	} else {
		n.prevToken.Store("")
	}
	now := time.Now()
	n.authMu.Lock()
	for t, exp := range n.authTokens {
		if !exp.IsZero() && !now.Before(exp) {
			delete(n.authTokens, t)
		}
	}
	if newTok != "" {
		n.authTokens[newTok] = time.Time{}
	}
	if old != "" && old != newTok {
		n.authTokens[old] = now.Add(n.tokenGrace)
	}
	n.authMu.Unlock()
}

// revertToPrevious falls back to prev when the gateway no longer accepts the
// current token (e.g. pending was lost on a gateway restart).
func (n *Node) revertToPrevious(prev string) {
	n.token.Store(prev)
	n.prevToken.Store("")
	n.authMu.Lock()
	n.authTokens = map[string]time.Time{}
	if prev != "" {
		n.authTokens[prev] = time.Time{}
	}
	n.authMu.Unlock()
}

// acceptNodeToken reports whether tok is accepted on gateway->node calls
// (current token, or the previous one within tokenGrace). With no token
// configured (dev/tests) all calls are accepted.
func (n *Node) acceptNodeToken(tok string) bool {
	n.authMu.RLock()
	defer n.authMu.RUnlock()
	if len(n.authTokens) == 0 {
		return n.currentToken() == ""
	}
	now := time.Now()
	for accepted, exp := range n.authTokens {
		if subtle.ConstantTimeCompare([]byte(accepted), []byte(tok)) == 1 {
			if exp.IsZero() || now.Before(exp) {
				return true
			}
		}
	}
	return false
}

// Count returns the number of sandboxes on this node.
func (n *Node) Count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.sbx)
}

func (e *entry) touch() { e.lastActive.Store(time.Now().UnixNano()) }

// idleSince is when e was last called or, if later, seen at work: the result of
// a job that ran for hours must not be deleted as soon as it is there.
func (e *entry) idleSince() time.Time {
	return time.Unix(0, max(e.lastActive.Load(), e.busyAt.Load()))
}

func (n *Node) get(id string) (*entry, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	e, ok := n.sbx[id]
	return e, ok && e.state.get() != proto.StateDestroyed
}

func (n *Node) isClosing() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.closing
}

// lock finds a sandbox and locks it for one lifecycle operation; the caller
// unlocks e.op. One that ended by itself is a goneError, and one whose record
// can't be used a conflictError.
func (n *Node) lock(id string) (*entry, error) {
	if n.moved() {
		return nil, errMoved
	}
	if err := n.gone(id); err != nil {
		return nil, err
	}
	e, err := n.lockAny(id)
	if err != nil {
		return nil, err
	}
	err = e.refuseUnusable()
	if err == nil {
		err = n.checkEnded(e)
	}
	if err != nil {
		e.op.Unlock()
		return nil, err
	}
	return e, nil
}

// lockAny is lock that also finds what is left of a sandbox that ended by
// itself, or that nobody can use. A sandbox that went away while waiting is not found.
func (n *Node) lockAny(id string) (*entry, error) {
	if n.moves.of(id) != nil {
		return nil, errMoving
	}
	e, ok := n.get(id)
	if !ok {
		return nil, n.notHere()
	}
	if e.rebuilding() != nil {
		return nil, errRebuilding // it takes minutes
	}
	e.op.Lock()
	if e.state.get() == proto.StateDestroyed {
		e.op.Unlock()
		return nil, runtime.ErrNotFound
	}
	if n.moved() {
		e.op.Unlock()
		return nil, errMoved
	}
	if n.isClosing() {
		e.op.Unlock()
		return nil, errClosing
	}
	if n.moves.of(id) != nil { // since a moment ago
		e.op.Unlock()
		return nil, errMoving
	}
	return e, nil
}

// reserve takes a place on the node for a new sandbox. Its entry comes
// locked: the caller unlocks e.op once the sandbox runs or ended, and then
// frees it, after it cleaned up.
func (n *Node) reserve(id string, policy *proto.EgressPolicy, vcpus, memoryMiB int) (*entry, error) {
	e := n.newEntry(id, policy)
	e.asked = proto.RoomOf(vcpus, memoryMiB)
	e.state.set(proto.StateCreating)
	e.op.Lock()
	if err := n.place(e); err != nil {
		return nil, err
	}
	return e, nil
}

const errExists = publicError("sandbox already exists")

// place gives e a place on the node, which may be the one that is held for it.
func (n *Node) place(e *entry) error {
	res, closed := n.resources(), n.entry().Closed
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closing {
		return errClosing
	}
	if _, ok := n.sbx[e.id]; ok {
		return errExists
	}
	if closed {
		return errFull // another node may do
	}
	if n.cfg.Capacity > 0 && len(n.sbx)+n.moves.places(e.id) >= n.cfg.Capacity {
		return errFull
	}
	// One that arrives from another node has its disk checked by then.
	if e.takesRoom() && !n.fits(res, e.id, e.room()) || res != nil && res.DiskFull() && e.state.get() == proto.StateCreating {
		return errNoRoom
	}
	n.sbx[e.id] = e
	delete(n.ended, e.id)
	n.moves.arrived(e.id)
	return nil
}

const errClosing = publicError("node is shutting down")

func (n *Node) newEntry(id string, policy *proto.EgressPolicy) *entry {
	return n.newEntryWith(id, policy, egress.New(id, policy))
}

// newEntryWith is newEntry with the proxy given, which has policy.
func (n *Node) newEntryWith(id string, policy *proto.EgressPolicy, proxy *egress.Proxy) *entry {
	e := &entry{id: id, policy: policy, proxy: proxy, meter: n.meter, out: newOutgoing(), asked: proto.RoomOf(0, 0)}
	e.state.moved = func(state string) { e.meter.moved(e, state) }
	e.vmID.Store(id)
	e.trim.at.Store(time.Now().UnixNano())
	e.proxy.Logger = n.log
	n.limitProxy(e.proxy)
	e.guestRT = transport.RoundTripper(nil)
	e.guestRT.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		port := uint32(proto.VsockControlPort)
		if addr == previewHost+":80" {
			port = proto.VsockPreviewPort
		}
		return e.out.dialed(n.cfg.Runtime.Dial(ctx, e.vm(), port))
	}
	e.guestCli = &guest.Client{Base: "http://guest", HTTP: &http.Client{Transport: tracedGuest{staysHere{e.guestRT}}}, MaxResponse: 1 << 20}
	return e
}

// limitProxy applies the operator's rules about the node and its network.
func (n *Node) limitProxy(p *egress.Proxy) {
	p.RefuseHost = !n.cfg.EgressHostAccess && n.cfg.Runtime.Name() != "local"
	p.AllowPrivate = n.cfg.EgressAllowPrivate
}

// opTimeout bounds an operation that goes on after its caller went away:
// stopping half-way would leave the node and the runtime disagreeing about
// the sandbox, or something running that nobody will ever delete.
const opTimeout = time.Minute

func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), opTimeout)
}

// started ends Create, Fork and RestoreSnapshot. If the caller is gone, the
// sandbox goes too: whoever asked for it counts it as failed. Caller holds
// e.op.
func (n *Node) started(ctx context.Context, e *entry) (*proto.NodeSandbox, error) {
	if err := ctx.Err(); err != nil {
		n.abandon(ctx, e)
		return nil, err
	}
	e.state.set(proto.StateRunning)
	e.touch()
	n.keep(e)
	return n.view(e), nil
}

// abandon removes a sandbox that failed to start, or that the runtime started
// but the node can't use. Caller holds e.op.
func (n *Node) abandon(ctx context.Context, e *entry) {
	dctx, cancel := detach(ctx)
	defer cancel()
	if err := n.cfg.Runtime.Destroy(dctx, e.vm()); err != nil && !errors.Is(err, runtime.ErrNotFound) {
		n.log.ErrorContext(ctx, "sandbox that failed to start is still in the runtime", "sandbox", e.id, "err", err)
		n.stuck(e)
		return
	}
	n.dropRun(e)
	n.end(e)
}

// Create boots a sandbox with its own egress proxy.
func (n *Node) Create(ctx context.Context, req proto.NodeCreateRequest) (_ *proto.NodeSandbox, err error) {
	ctx, end := n.op(ctx, "create", sandboxAttr(req.ID), telemetry.String("safepit.template", req.Template),
		telemetry.Int("safepit.vcpus", req.VCPUs), telemetry.Int("safepit.memory_mib", req.MemoryMiB), telemetry.Int("safepit.disk_mib", req.DiskMiB),
		telemetry.Int("safepit.env.count", len(req.Env)), telemetry.Bool("safepit.run", req.Run != nil))
	defer end(&err)
	if req.ID == "" {
		return nil, publicError("id is required")
	}
	e, err := n.reserve(req.ID, req.Egress, req.VCPUs, req.MemoryMiB)
	if err != nil {
		return nil, err
	}
	e.idle = req.IdleLimits
	defer e.op.Unlock()
	defer n.free(e)
	if err := e.takeAuth(req.Auth); err != nil {
		n.end(e)
		return nil, err
	}
	_, proxied := step(ctx, "node.egress_setup", telemetry.Bool("safepit.egress.intercept", interceptEnabled(e.policy)), telemetry.Int("safepit.egress.credential.count", credentialCount(e.policy)))
	if err := n.startProxy(e); err != nil {
		proxied(&err)
		n.end(e)
		return nil, err
	}
	proxied(nil)
	env := withPolicyEnv(maps.Clone(req.Env), e.policy)
	e.setSpec(runtime.Spec{
		ID:         req.ID,
		Template:   req.Template,
		Env:        env,
		VCPUs:      req.VCPUs,
		MemoryMiB:  req.MemoryMiB,
		DiskMiB:    req.DiskMiB,
		EgressAddr: e.egressAddr,
		AgentAuth:  len(e.auth) > 0,
	})
	spec := e.spec
	if interceptEnabled(e.policy) {
		spec.CACert = e.proxy.CACertPEM()
	}
	inst, err := n.cfg.Runtime.Create(ctx, spec)
	if err != nil {
		n.abandon(ctx, e)
		return nil, err
	}
	if inst != nil {
		telemetry.SpanFrom(ctx).Set(telemetry.String("safepit.create.path", inst.Path))
	}
	if inst != nil && inst.GuestTold {
		n.guestTold(e, nil)
	} else {
		if err := n.pushGuestEnv(ctx, e, firstCallTimeout); err != nil {
			n.abandon(ctx, e)
			return nil, fmt.Errorf("node: guest env: %w", err)
		}
		n.guestTold(e, n.writeCACert(ctx, e))
	}
	if err := n.writePlaceholders(ctx, e, firstCallTimeout); err != nil {
		n.abandon(ctx, e)
		return nil, err
	}
	n.measureDisk(e)
	actx, cancel := context.WithTimeout(ctx, firstCallTimeout)
	defer cancel()
	if err := n.pushAuth(actx, e); err != nil {
		n.abandon(ctx, e)
		return nil, fmt.Errorf("node: %w", err)
	}
	n.startBurst(ctx, e, req.BurstVCPUs)
	if err := n.startRun(ctx, e, req.Run); err != nil {
		n.abandon(ctx, e)
		return nil, err
	}
	ns, err := n.started(ctx, e)
	if err == nil {
		ns.AgentAuth = e.agents()
	}
	return ns, err
}

// startProxy opens the per-sandbox egress listener. Local runtime: loopback
// TCP. Runtimes implementing EgressBinder (Firecracker) provide the host
// socket themselves: <uds_path>_10001, which the guest reaches over vsock.
func (n *Node) startProxy(e *entry) error {
	var (
		ln  net.Listener
		err error
	)
	if b, ok := n.cfg.Runtime.(runtime.EgressBinder); ok {
		ln, err = b.EgressListen(e.vm())
		if err != nil {
			return err
		}
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
	}
	n.serveProxy(e, ln)
	return nil
}

// serveProxy is startProxy on a listener that is there.
func (n *Node) serveProxy(e *entry, ln net.Listener) {
	e.egressAddr = ln.Addr().Network() + ":" + ln.Addr().String()
	p := handover.NewPausable(ln)
	if n.cfg.From != nil && !n.accepts.Load() {
		// The process before this one goes on with it if the handover fails, and
		// what this one took by then would be cut. Own has it accept.
		p.Pause()
	}
	limited := egress.LimitListener(p, maxEgressConns)
	e.proxyLn, e.proxyConns = p, limited
	e.proxySrv = &http.Server{Handler: e.proxy, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go e.proxySrv.Serve(outListener{limited, e.out})
}

// stopProxy stops serving the sandbox's proxy and closes idle upstream
// connections. The Proxy object (and its counters and CA) is kept so a
// hibernate/restore cycle can reopen the listener with the same identity.
func (n *Node) stopProxy(e *entry) {
	if e.proxySrv != nil {
		e.proxySrv.Close()
		e.proxySrv = nil
	}
	if e.proxyLn != nil {
		e.proxyLn.Close()
		e.proxyLn = nil
	}
	e.proxy.Close()
}

// writeCACert installs the egress proxy's CA certificate in a running guest
// (caCertPath and the system trust store) when TLS interception is enabled.
func (n *Node) writeCACert(ctx context.Context, e *entry) error {
	if !interceptEnabled(e.policy) {
		return nil
	}
	pemBytes := e.proxy.CACertPEM()
	if len(pemBytes) == 0 {
		return nil
	}
	wctx, cancel := context.WithTimeout(ctx, guestCallTimeout)
	defer cancel()
	if err := e.guestCli.SetCA(wctx, pemBytes); err != nil {
		return fmt.Errorf("egress CA: %w", err)
	}
	return nil
}

// writePlaceholders gives the guest the files in the policy of e. A guest that
// is too old for them can't run a sandbox that was promised a login.
func (n *Node) writePlaceholders(ctx context.Context, e *entry, limit time.Duration) error {
	if e.policy == nil {
		return nil
	}
	var files []proto.PlaceholderFile
	for _, c := range e.policy.Credentials {
		files = append(files, c.Files...)
	}
	if len(files) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := e.guestCli.PutPlaceholders(ctx, files)
	var se *guest.StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return publicError("the template of this sandbox is too old for agent accounts: update it")
	}
	if err != nil {
		return fmt.Errorf("node: login files: %w", err)
	}
	return nil
}

// guestEnvFor returns the environment pushed to the guest: the spec's env
// plus the sandbox id. The node owns the id, so a fork gets its own.
func guestEnvFor(e *entry) map[string]string {
	env := maps.Clone(e.spec.Env)
	if env == nil {
		env = map[string]string{}
	}
	env["SAFEPIT_SANDBOX_ID"] = e.id
	return withPolicyEnv(env, e.policy)
}

// guestCallTimeout bounds a call that a later request makes again when it
// fails; firstCallTimeout one that fails the create, for a guest that shares a
// busy machine with others that start.
const (
	guestCallTimeout = 2 * time.Second
	firstCallTimeout = 30 * time.Second
)

// pushGuestEnv pushes the sandbox env into the guest agent (PUT /v1/env).
func (n *Node) pushGuestEnv(ctx context.Context, e *entry, limit time.Duration) error {
	wctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return e.guestCli.SetEnv(wctx, guestEnvFor(e))
}

// tellGuest gives a running guest all that is its own: environment, clock,
// random state, proxy CA and agent sessions. After a restore or a fork it has those of the
// sandbox in the snapshot. A failure doesn't fail the lifecycle operation; the
// next request tries again. Caller holds e.op.
func (n *Node) tellGuest(ctx context.Context, e *entry) {
	err := errors.Join(n.pushGuestEnv(ctx, e, guestCallTimeout), n.syncGuest(ctx, e), n.writeCACert(ctx, e), n.writePlaceholders(ctx, e, guestCallTimeout))
	actx, cancel := context.WithTimeout(ctx, guestCallTimeout)
	defer cancel()
	n.guestTold(e, errors.Join(err, n.pushAuth(actx, e)))
}

func (n *Node) guestTold(e *entry, err error) {
	e.guestStale, e.toldAt = err != nil, time.Now()
	if err != nil {
		n.log.Warn("the guest could not be told its settings", "sandbox", e.id, "err", err)
	}
}

// syncGuest pushes the current clock and fresh entropy to a guest after a
// resume, restore or fork (forks share RNG state).
func (n *Node) syncGuest(ctx context.Context, e *entry) error {
	entropy := make([]byte, 32)
	if _, err := rand.Read(entropy); err != nil {
		return fmt.Errorf("entropy: %w", err)
	}
	sctx, cancel := context.WithTimeout(ctx, guestCallTimeout)
	defer cancel()
	res, err := e.guestCli.Sync(sctx, proto.SyncRequest{UnixNano: time.Now().UnixNano(), Entropy: entropy})
	if err != nil {
		return fmt.Errorf("clock and entropy: %w", err)
	}
	n.log.DebugContext(ctx, "guest synced", "sandbox", e.id, "clock_set", res.ClockSet, "reseeded", res.Reseeded)
	return nil
}

// stuck keeps the place of a sandbox that has to go and that the runtime could
// not destroy, or not quite. Nobody can use it any more, and the reaper tries
// again until it is gone. Caller holds e.op.
func (n *Node) stuck(e *entry) {
	n.stopProxy(e)
	e.guestRT.CloseIdleConnections()
	e.state.set(proto.StateError)
}

// end makes a sandbox not found, while its id and its place stay taken until
// free. Whatever deletes its files comes in between: afterwards they could be
// those of another sandbox with the same id. Caller holds e.op.
func (n *Node) end(e *entry) {
	n.stopProxy(e)
	e.guestRT.CloseIdleConnections()
	e.state.set(proto.StateDestroyed)
}

// free gives away the id and the place of a sandbox, if it ended.
func (n *Node) free(e *entry) {
	if e.state.get() != proto.StateDestroyed {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.sbx, e.id)
}

func (n *Node) view(e *entry) *proto.NodeSandbox {
	in, out := e.bytes()
	v := &proto.NodeSandbox{
		IdlePauseSec:   e.shownIdle.Load(),
		RunEndsAt:      e.runEndsAt(),
		CPULimit:       e.shownCPU.Load(),
		BurstVCPUs:     int(e.burst.Load()),
		ID:             e.id,
		State:          e.state.get(),
		StateReason:    e.unusable(),
		Runtime:        n.cfg.Runtime.Name(),
		PauseReason:    e.pauseReason(),
		LastActive:     e.idleSince(),
		EgressBytesIn:  e.egressIn + in,
		EgressBytesOut: e.egressOut + out,
		Rebuild:        e.rebuilds.Load().view(),
		Run:            e.run.shown.Load(),
	}
	if _, ok := n.cfg.Runtime.(runtime.Resizer); ok {
		if s := e.sizes.Load(); s != nil {
			v.Size, v.NextSize, v.SizeRevert = &s.now, s.next, s.revert
		}
	}
	return v
}

// Get returns a sandbox's state.
func (n *Node) Get(id string) (*proto.NodeSandbox, error) {
	if err := n.gone(id); err != nil {
		return nil, err
	}
	e, ok := n.get(id)
	if !ok {
		return nil, n.notHere()
	}
	return n.view(e), nil
}

// List returns every sandbox on the node.
func (n *Node) List() []proto.NodeSandbox {
	arriving := n.moves.arriving()
	n.mu.Lock()
	es := make([]*entry, 0, len(n.sbx))
	for id, e := range n.sbx {
		if _, ended := n.ended[id]; !ended && !arriving[id] {
			es = append(es, e)
		}
	}
	n.mu.Unlock()
	out := make([]proto.NodeSandbox, 0, len(es))
	for _, e := range es {
		if v := n.view(e); v.State != proto.StateDestroyed {
			out = append(out, *v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ensureRunning resumes a paused sandbox or restores a hibernated one.
// Caller holds e.op.
func (n *Node) ensureRunning(ctx context.Context, e *entry) error {
	if !e.suspendedAt.IsZero() {
		return errSuspended
	}
	if err := e.mayStart(); err != nil {
		return err
	}
	if e.state.get() != proto.StateRunning && n.sleep.on() {
		return errAllSleep
	}
	switch e.state.get() {
	case proto.StateRunning:
		if e.guestStale && time.Since(e.toldAt) >= n.retellAfter {
			// Without the caller: one that never waits long enough would keep a
			// fork with the random state of its source.
			n.tellGuest(context.WithoutCancel(ctx), e)
		}
		e.setPausedBy("") // see pauseAgain
		return nil
	case proto.StatePaused:
		ctx, cancel := detach(ctx)
		defer cancel()
		didNotRun, err := n.aboutToRun(ctx, e, false)
		if err != nil {
			return err
		}
		if err := n.resume(ctx, e); err != nil {
			didNotRun()
			if e.manifest == nil {
				return err
			}
			// Hibernation got as far as the runtime's Destroy, which failed and
			// may have left half a VM. The snapshot has everything.
			if derr := n.cfg.Runtime.Destroy(ctx, e.vm()); derr != nil && !errors.Is(derr, runtime.ErrNotFound) {
				return fmt.Errorf("node: resume: %v; destroy: %w", err, derr)
			}
			e.state.set(proto.StateHibernated)
			return n.ensureRunning(ctx, e)
		}
		e.manifest = nil // out of date from here on
		if e.guestStale || e.authOut {
			n.tellGuest(ctx, e)
		} else {
			n.guestTold(e, n.syncGuest(ctx, e))
		}
	case proto.StateHibernated:
		if err := n.canRestore(e.manifest); err != nil {
			return err
		}
		if err := n.clearLeftover(ctx, e); err != nil {
			return fmt.Errorf("node: after a failed resume: %w", err)
		}
		store, err := n.storeOf(ctx, e)
		if err != nil {
			return err
		}
		done, err := n.roomToWake(e)
		if err != nil {
			return err
		}
		defer done()
		didNotRun, err := n.aboutToRun(ctx, e, false)
		if err != nil {
			return err
		}
		// A runtime implementing EgressBinder freed the sandbox's socket
		// directory on destroy: reopen the proxy listener under the same id
		// before restoring (the Proxy object, counters and CA are reused).
		// A sandbox hibernated by the process before this one has none yet.
		// Nothing may fail in between: only Restore removes that directory
		// again when the sandbox doesn't start.
		if _, ok := n.cfg.Runtime.(runtime.EgressBinder); ok || e.proxyLn == nil {
			n.stopProxy(e)
			if err := n.startProxy(e); err != nil {
				didNotRun()
				return err
			}
		}
		e.spec.EgressAddr = e.egressAddr
		if _, err := n.wake(ctx, e, store); err != nil {
			if errors.Is(err, runtime.ErrSnapshotUsed) {
				// Resuming that snapshot again would pair its memory with a
				// newer disk, and nothing runs: the sandbox is lost.
				n.log.ErrorContext(ctx, "sandbox lost: its guest may have run before its wake failed", "sandbox", e.id, "err", err)
				n.stuck(e)
				n.cfg.Metrics.Lost("its guest may have run before its wake failed")
				n.tell(ctx, e, proto.EventSandboxError, "its guest may have run before its wake failed")
				return err
			}
			didNotRun()
			e.leftover = true
			if cerr := n.clearLeftover(ctx, e); cerr != nil {
				n.log.ErrorContext(ctx, "sandbox that failed to resume is still in the runtime", "sandbox", e.id, "err", cerr)
			}
			return err
		}
		e.manifest = nil
		e.guestRT.CloseIdleConnections() // they led to the VM before
		// It runs now: a caller that went away must not leave it with the
		// clock and the random state of the snapshot.
		ctx, cancel := detach(ctx)
		defer cancel()
		n.tellGuest(ctx, e)
		e.setPausedBy("")
		n.beginRun(e)
		e.state.set(proto.StateRunning)
		n.keep(e)
	default:
		return publicError("sandbox is " + e.state.get())
	}
	e.carried = false
	e.setPausedBy("")
	n.beginRun(e)
	e.state.set(proto.StateRunning)
	e.touch()
	n.tell(ctx, e, proto.EventSandboxStarted, "")
	return nil
}

// hibernateSnapshot writes e's snapshot for its hibernation: the runtime gives
// the store the sandbox's own files where it can (runtime.Hibernator).
func (n *Node) hibernateSnapshot(ctx context.Context, e *entry, store snapshot.SnapshotStore) (_ *snapshot.Manifest, err error) {
	ctx, end := n.op(ctx, "hibernate", sandboxAttr(e.id))
	defer end(&err)
	if h, ok := n.cfg.Runtime.(runtime.Hibernator); ok {
		return h.Hibernate(ctx, e.vm(), store, hibernatePrefix(e.id))
	}
	return n.cfg.Runtime.Snapshot(ctx, e.vm(), store, hibernatePrefix(e.id))
}

// wake restores e from the snapshot of its hibernation, which the runtime may
// take back instead of copying it.
func (n *Node) wake(ctx context.Context, e *entry, store snapshot.SnapshotStore) (_ *runtime.Instance, err error) {
	ctx, end := n.op(ctx, "wake", sandboxAttr(e.id))
	defer end(&err)
	spec := e.spec
	// Only the next hibernation, which waits for the memory, and Destroy touch it.
	spec.OwnSnapshot = true
	if h, ok := n.cfg.Runtime.(runtime.Hibernator); ok {
		return h.Wake(ctx, spec, store, e.manifest)
	}
	return n.cfg.Runtime.Restore(ctx, spec, store, e.manifest)
}

// clearLeftover destroys what a failed resume left in the runtime: a hibernated
// sandbox has nothing there. Caller holds e.op.
func (n *Node) clearLeftover(ctx context.Context, e *entry) error {
	if !e.leftover {
		return nil
	}
	ctx, cancel := detach(ctx)
	defer cancel()
	if err := n.cfg.Runtime.Destroy(ctx, e.vm()); err != nil && !errors.Is(err, runtime.ErrNotFound) {
		return err
	}
	e.leftover = false
	return nil
}

// Pause pauses a running sandbox until a client resumes it: no call wakes it,
// also when the reaper had paused or hibernated it before.
func (n *Node) Pause(ctx context.Context, id string) (*proto.NodeSandbox, error) {
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	n.trimForPause(ctx, e)
	ran := e.state.get() == proto.StateRunning
	if err := n.pauseLocked(ctx, e); err != nil {
		return nil, err
	}
	if ran {
		n.tell(ctx, e, proto.EventSandboxPaused, proto.PausedByUser)
	}
	if err := n.pausedByUser(e); err != nil {
		return nil, err
	}
	return n.view(e), nil
}

func (n *Node) pauseLocked(ctx context.Context, e *entry) error {
	return n.pauseWiping(ctx, e, n.hibernates())
}

// pauseWiping is pauseLocked that says whether a snapshot may follow: then no
// agent session may stay in the guest.
func (n *Node) pauseWiping(ctx context.Context, e *entry, wipe bool) error {
	if e.state.get() != proto.StateRunning {
		return nil
	}
	ctx, cancel := detach(ctx)
	defer cancel()
	if err := n.pullAuth(ctx, e, wipe); err != nil {
		if wipe {
			n.putBack(ctx, e)
			return fmt.Errorf("node: not paused, its snapshot could have an agent session: %w", err)
		}
		n.log.WarnContext(ctx, "agent session not read before a pause", "sandbox", e.id, "err", err)
	}
	return n.pauseVM(ctx, e)
}

// pauseVM is what pauseLocked does once the sessions are read.
func (n *Node) pauseVM(ctx context.Context, e *entry) (err error) {
	ctx, end := n.op(ctx, "pause", sandboxAttr(e.id))
	defer end(&err)
	e.guestRT.CloseIdleConnections() // the guest still sees that they end
	if err := n.cfg.Runtime.Pause(ctx, e.vm()); err != nil {
		n.putBack(ctx, e)
		return err
	}
	e.state.set(proto.StatePaused)
	e.pausedAt = time.Now()
	n.pausedAfterRun(e)
	return nil
}

// Resume makes a sandbox running again.
func (n *Node) Resume(ctx context.Context, id string) (*proto.NodeSandbox, error) {
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	if err := n.ensureRunning(ctx, e); err != nil {
		return nil, err
	}
	return n.view(e), nil
}

// snapshotFor writes src's memory and disk to store for a fork. The caller
// deletes prefix when the fork no longer needs it; on failure nothing is left
// there. Caller holds src.op.
func (n *Node) snapshotFor(ctx context.Context, src *entry, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	m, err := n.cfg.Runtime.Snapshot(ctx, src.vm(), store, prefix)
	// Firecracker resets the guest's vsock connections when it takes a
	// snapshot: the next request needs a new one.
	src.guestRT.CloseIdleConnections()
	if err != nil {
		n.cleanupPrefix(store, prefix)
		return nil, err
	}
	return m, nil
}

// forkStore is where the copy of a sandbox like spec goes for one fork on this
// node: n.forks, unless the disk may be too small for it.
func (n *Node) forkStore(spec runtime.Spec, prefix string) (snapshot.SnapshotStore, error) {
	if n.diskRoomFor("a fork", spec.MemoryBytes()) != nil {
		return n.passing(n.cfg.Snapshots, prefix)
	}
	return n.passing(n.forks, prefix)
}

// Fork snapshots a sandbox and boots a copy under newID, with the same egress
// policy.
func (n *Node) Fork(ctx context.Context, id, newID string) (*proto.NodeSandbox, error) {
	return n.ForkAs(ctx, id, proto.NodeForkRequest{NewID: newID})
}

// ForkAs is Fork for a copy that may differ from its source.
func (n *Node) ForkAs(ctx context.Context, id string, req proto.NodeForkRequest) (_ *proto.NodeSandbox, err error) {
	ctx, end := n.op(ctx, "fork", sandboxAttr(req.NewID), telemetry.String("safepit.fork.source.id", id))
	defer end(&err)
	newID := req.NewID
	src, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	release := sync.OnceFunc(src.op.Unlock)
	defer release()
	if st := src.state.get(); st == proto.StateError {
		return nil, publicError("sandbox is " + st) // it is being deleted
	}
	if !src.suspendedAt.IsZero() {
		return nil, errSuspended
	}
	if len(src.auth) > 0 {
		return nil, errForkWithAuth
	}
	if err := n.refuseWhileRun(ctx, src); err != nil {
		return nil, err
	}
	// The place first: there is no point in copying gigabytes for a fork that
	// can't start here.
	policy := req.Egress
	if policy == nil {
		policy = clonePolicy(src.policy)
	}
	e, err := n.reserve(newID, policy, src.spec.VCPUs, src.spec.MemoryMiB)
	if err != nil {
		return nil, err
	}
	e.idle = req.IdleLimits
	defer e.op.Unlock()
	defer n.free(e)
	spec := src.spec
	spec.Next = nil // the copy is as big as its source is
	m := src.manifest
	store, err := n.storeOf(ctx, src)
	if err != nil {
		n.end(e)
		return nil, err
	}
	forker, direct := n.cfg.Runtime.(runtime.Forker)
	direct = direct && m == nil
	if m == nil && !direct {
		prefix := "sandboxes/" + newID + "/fork/"
		if store, err = n.forkStore(spec, prefix); err != nil {
			n.end(e)
			return nil, err
		}
		if m, err = n.snapshotFor(ctx, src, store, prefix); err != nil {
			n.end(e)
			return nil, err
		}
		defer n.cleanupPrefix(store, prefix)
		release()
	}
	// Otherwise the source is hibernated and stays locked: its own snapshot
	// must not be deleted or replaced while the fork reads it.

	if err := n.startProxy(e); err != nil {
		n.end(e)
		return nil, err
	}
	spec.ID, spec.Name = newID, ""
	spec.Env = withPolicyEnv(maps.Clone(spec.Env), e.policy)
	spec.EgressAddr = e.egressAddr
	e.setSpec(spec)
	if direct {
		_, err = forker.Fork(ctx, src.vm(), spec, func() {
			src.guestRT.CloseIdleConnections() // as in snapshotFor
			release()
		})
	} else {
		_, err = n.cfg.Runtime.Restore(ctx, spec, store, m)
	}
	if err != nil {
		n.abandon(ctx, e)
		return nil, err
	}
	n.tellGuest(ctx, e)
	return n.started(ctx, e)
}

// SnapshotForFork snapshots the source sandbox into the shared snapshot
// store under sandboxes/<newID>/fork/ so another node can restore the fork.
func (n *Node) SnapshotForFork(ctx context.Context, id, newID string) (*proto.NodeSnapshotResponse, error) {
	return n.SnapshotForForkAs(ctx, id, proto.NodeSnapshotRequest{NewID: newID})
}

// SnapshotForForkAs is SnapshotForFork with a key for the way.
func (n *Node) SnapshotForForkAs(ctx context.Context, id string, req proto.NodeSnapshotRequest) (*proto.NodeSnapshotResponse, error) {
	newID := req.NewID
	if newID == "" {
		return nil, publicError("new_id is required")
	}
	if n.cfg.Snapshots == nil {
		return nil, publicError("node has no snapshot store")
	}
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	release := onceUnlock(e)
	defer release()
	if !e.suspendedAt.IsZero() {
		return nil, errSuspended
	}
	if len(e.auth) > 0 {
		return nil, errForkWithAuth
	}
	if err := n.refuseWhileRun(ctx, e); err != nil {
		return nil, err
	}
	prefix := "sandboxes/" + newID + "/fork/"
	store, err := n.storeToWrite(req.Key, prefix)
	if err != nil {
		return nil, err
	}
	res := &proto.NodeSnapshotResponse{
		ManifestPrefix: prefix,
		Env:            maps.Clone(e.spec.Env),
		VCPUs:          e.spec.VCPUs,
		MemoryMiB:      e.spec.MemoryMiB,
		DiskMiB:        e.spec.DiskMiB,
		SizeRevert:     e.spec.Revert,
		Egress:         clonePolicy(e.policy),
	}
	if _, ok := n.cfg.Runtime.(runtime.Saver); ok {
		// The source is not held while its files are sent to the store.
		_, err = n.save(ctx, e, store, prefix, runtime.SaveOptions{ForFork: true}, release)
	} else {
		byUser := e.pausedBy == proto.PausedByUser
		if byUser {
			e.copying = true
			defer func() { e.copying = false }()
		}
		if !byUser || e.state.get() != proto.StatePaused {
			if err = n.ensureRunning(ctx, e); err != nil {
				return nil, err
			}
		}
		if byUser {
			defer n.pauseAgain(ctx, e)
		}
		e.touch()
		_, err = n.snapshotFor(ctx, e, store, prefix)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

func clonePolicy(p *proto.EgressPolicy) *proto.EgressPolicy {
	if p == nil {
		return nil
	}
	c := *p
	if p.BlockPrivate != nil {
		v := *p.BlockPrivate
		c.BlockPrivate = &v
	}
	c.AllowDomains = append([]string(nil), p.AllowDomains...)
	c.UpgradeHTTPS = append([]string(nil), p.UpgradeHTTPS...)
	c.Credentials = append([]proto.Credential(nil), p.Credentials...)
	return &c
}

// DeleteSnapshotPrefix removes every snapshot blob and manifest under prefix
// from the node's SnapshotStore. Errors on individual deletes are logged and
// the first one is returned.
func (n *Node) DeleteSnapshotPrefix(ctx context.Context, prefix string) error {
	if n.cfg.Snapshots == nil {
		return publicError("node has no snapshot store")
	}
	if prefix == "" {
		return publicError("prefix is required")
	}
	return n.deletePrefix(ctx, n.cfg.Snapshots, prefix)
}

func (n *Node) deletePrefix(ctx context.Context, store snapshot.SnapshotStore, prefix string) error {
	infos, err := store.List(ctx, prefix)
	if err != nil {
		return err
	}
	remove := func(key string) error { return store.Delete(ctx, key) }
	if b, ok := store.(snapshot.BulkDeleter); ok {
		keys := make([]string, len(infos))
		for i, in := range infos {
			keys[i] = in.Key
		}
		failed := b.DeleteAll(ctx, keys)
		remove = func(key string) error { return failed[key] }
	}
	var firstErr error
	for _, in := range infos {
		if err := remove(in.Key); err != nil {
			n.log.WarnContext(ctx, "snapshot cleanup: delete failed", "key", in.Key, "err", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	// Blocks that only the deleted lists named: the next sweep retries.
	if sw, ok := store.(snapshot.Sweeper); ok && firstErr == nil {
		if err := sw.Sweep(ctx, prefix); err != nil {
			n.log.WarnContext(ctx, "snapshot cleanup: sweep failed", "prefix", prefix, "err", err)
		}
	}
	return firstErr
}

// cleanupSnapshotPrefix is the best-effort cleanup used on failed restores.
func (n *Node) cleanupSnapshotPrefix(prefix string) {
	if n.cfg.Snapshots == nil || prefix == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := n.DeleteSnapshotPrefix(ctx, prefix); err != nil {
		n.log.WarnContext(ctx, "snapshot cleanup failed", "prefix", prefix, "err", err)
	}
}

// RestoreSnapshot boots a new sandbox on this node from a manifest written
// by another node into the shared snapshot store (cross-node fork). If the
// restore fails, the blobs under manifest_prefix are deleted (best effort)
// so a failed fork does not leak objects in the shared store, unless others
// start from them too.
func (n *Node) RestoreSnapshot(ctx context.Context, req proto.NodeRestoreRequest) (_ *proto.NodeSandbox, err error) {
	ctx, end := n.op(ctx, "restore", sandboxAttr(req.ID))
	defer end(&err)
	if req.ID == "" || req.ManifestPrefix == "" {
		return nil, publicError("id and manifest_prefix are required")
	}
	if n.cfg.Snapshots == nil {
		return nil, publicError("node has no snapshot store")
	}
	fail := func(err error) (*proto.NodeSandbox, error) {
		if !req.KeepSnapshot {
			n.cleanupSnapshotPrefix(req.ManifestPrefix)
		}
		return nil, err
	}
	store, m, err := n.readManifest(ctx, req.Key, req.ManifestPrefix)
	if err != nil {
		return fail(err)
	}
	e, err := n.reserve(req.ID, req.Egress, req.VCPUs, req.MemoryMiB)
	if nodeFull(err) {
		return nil, err // another node may start from the snapshot; the gateway deletes it
	}
	if err != nil {
		return fail(err)
	}
	e.idle = req.IdleLimits
	defer e.op.Unlock()
	defer n.free(e)
	if err := n.startProxy(e); err != nil {
		n.end(e)
		return fail(err)
	}
	env := withPolicyEnv(maps.Clone(req.Env), e.policy)
	spec := runtime.Spec{
		ID:         req.ID,
		Template:   req.Template,
		Env:        env,
		VCPUs:      req.VCPUs,
		MemoryMiB:  req.MemoryMiB,
		DiskMiB:    req.DiskMiB,
		EgressAddr: e.egressAddr,
		NoTemplate: m.NoTemplate,
		Revert:     req.SizeRevert,
	}
	e.setSpec(spec)
	// It was made for this sandbox, and is under its prefix as long as it lives.
	// One that others start from too goes as soon as all of them did.
	spec.OwnSnapshot = strings.HasPrefix(req.ManifestPrefix, "sandboxes/"+req.ID+"/") && !req.KeepSnapshot
	if _, err := n.cfg.Runtime.Restore(ctx, spec, store, m); err != nil {
		n.abandon(ctx, e)
		return fail(err)
	}
	n.tellGuest(ctx, e)
	ns, err := n.started(ctx, e)
	if err != nil {
		return fail(err)
	}
	if spec.OwnSnapshot && m.Run != "" {
		n.dropWhenRead(e, req.ManifestPrefix)
	}
	return ns, nil
}

// SetEgress replaces a sandbox's egress policy live. For a hibernated one the
// change is on disk when it returns.
func (n *Node) SetEgress(id string, p proto.EgressPolicy) error {
	e, err := n.lock(id)
	if err != nil {
		return err
	}
	defer e.op.Unlock()
	if st := e.state.get(); st == proto.StateError { // see stuck
		return publicError("sandbox is " + st)
	}
	spec := e.spec
	spec.Env = withPolicyEnv(maps.Clone(spec.Env), &p)
	if e.recorded {
		if err := n.record(e, &p, spec); err != nil {
			return fmt.Errorf("node: hibernation record: %w", err)
		}
	}
	// The next process must not adopt the VM with the policy before.
	if e.kept {
		if err := n.saveRunning(e, &p, spec); err != nil {
			if err := n.unkeep(e); err != nil {
				return err
			}
			n.log.Warn("the sandbox will not outlive a restart of its node", "sandbox", e.id, "err", err)
		}
	}
	e.policy = &p
	e.setSpec(spec)
	e.proxy.SetPolicy(p)
	n.askOlder(MsgPolicy, handoverPolicy{e.id, p})
	if p.Intercepts() {
		if e.state.get() == proto.StateRunning {
			n.tellGuest(context.Background(), e)
		} else {
			e.guestStale = true // told when it runs again
		}
	}
	return nil
}

// Destroy removes a sandbox and its snapshots.
func (n *Node) Destroy(ctx context.Context, id string) error {
	if e, ok := n.get(id); ok {
		if err := e.stopRebuild(ctx); err != nil {
			return err
		}
	}
	e, err := n.lockAny(id)
	if errors.Is(err, runtime.ErrNotFound) && n.gone(id) != nil {
		return nil // the reaper was first
	}
	if err != nil {
		return err
	}
	defer e.op.Unlock()
	return n.destroyLocked(ctx, e)
}

// errNotIdle refuses ExpireIdle.
var errNotIdle = errors.New("sandbox is not idle")

// ExpireIdle destroys a sandbox that is paused or hibernated and has been idle
// for that long, see idleSince. The time is this node's, and a call that comes in between wins.
func (n *Node) ExpireIdle(ctx context.Context, id string, idle time.Duration) error {
	e, ok := n.get(id)
	if !ok {
		return n.notHere()
	}
	if !e.op.TryLock() {
		return errNotIdle // a lifecycle operation is running
	}
	defer e.op.Unlock()
	if n.isClosing() {
		return errClosing
	}
	if n.moves.of(id) != nil {
		return errMoving
	}
	switch e.state.get() {
	case proto.StateDestroyed:
		return runtime.ErrNotFound
	case proto.StatePaused, proto.StateHibernated:
	default:
		return errNotIdle
	}
	if !e.suspendedAt.IsZero() || e.leases.active(e, time.Now()) || idle <= 0 || time.Since(e.idleSince()) < idle {
		return errNotIdle
	}
	if err := n.destroyLocked(ctx, e); err != nil {
		return err
	}
	n.log.InfoContext(ctx, "deleted for being idle", "sandbox", id)
	return nil
}

func (n *Node) destroyLocked(ctx context.Context, e *entry) (err error) {
	ctx, end := n.op(ctx, "destroy", sandboxAttr(e.id))
	defer end(&err)
	ctx, cancel := detach(ctx)
	defer cancel()
	// First, or the next start would bring the sandbox back.
	if _, err := n.aboutToRun(ctx, e, true); err != nil {
		return err
	}
	if err := n.unkeep(e); err != nil {
		return err
	}
	e.badRecord.Store(nil) // without its record the VM is only a leftover
	if e.state.get() != proto.StateHibernated || e.leftover {
		if err := n.cfg.Runtime.Destroy(ctx, e.vm()); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			n.stuck(e)
			return err
		}
	}
	n.end(e)
	defer n.free(e)
	n.dropHistory(e)
	n.dropRun(e)
	n.dropGuard(e)
	n.dropKey(e.id)
	if n.cfg.Snapshots != nil {
		if err := n.DeleteSnapshotPrefix(ctx, "sandboxes/"+e.id+"/"); err != nil {
			n.log.ErrorContext(ctx, "snapshots of a destroyed sandbox are still in the store", "sandbox", e.id, "err", err)
			return nil
		}
	}
	if n.records != nil {
		if err := n.records.forget(e.id); err != nil {
			n.log.WarnContext(ctx, "the mark of a destroyed sandbox is still there", "sandbox", e.id, "err", err)
		}
	}
	return nil
}

// closeParallel bounds the sandboxes that Close destroys or leaves at once. One
// that Close only waits for, for an operation or for its memory, is not counted.
const closeParallel = 16

// Close destroys every sandbox, except those that the next process can resume
// or adopt (see Config.StateDir). It returns once it is done with all of them.
func (n *Node) Close() error {
	if n.moved() {
		n.closeMoved()
		return nil
	}
	if n.cfg.From != nil && !n.owned.Load() {
		n.giveBack()
		return nil
	}
	n.mu.Lock()
	n.closing = true
	es := make([]*entry, 0, len(n.sbx))
	for _, e := range n.sbx {
		es = append(es, e)
	}
	n.mu.Unlock()
	errs := make([]error, len(es))
	places := make(chan struct{}, closeParallel)
	var wg sync.WaitGroup
	for i, e := range es {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := n.closeOne(e, places); err != nil {
				errs[i] = fmt.Errorf("destroy %s: %w", e.id, err)
			}
		}()
	}
	wg.Wait()
	n.meterAll()
	errs = append(errs, n.cfg.Runtime.Close())
	n.events.end()
	if n.records != nil {
		n.records.close()
	}
	return errors.Join(errs...)
}

func (n *Node) closeOne(e *entry, places chan struct{}) error {
	_ = e.stopRebuild(context.Background())
	e.op.Lock()
	defer e.op.Unlock()
	if e.state.get() == proto.StateDestroyed || e.unusable() != "" {
		return nil
	}
	n.awaitMemory(e)
	if e.guard.MaxRun != nil || e.guard.CPU != nil || e.guard.Egress != nil {
		n.saveClock(e) // with the last call, and what it used
	}
	places <- struct{}{}
	defer func() { <-places }()
	if left, err := n.leave(context.Background(), e); left {
		n.saveHistory(e)
		return err
	}
	if n.leaveRunning(e) {
		n.saveHistory(e)
		return nil
	}
	return n.destroyLocked(context.Background(), e)
}

// Run drives auto-pause and hibernation, and destroys what is stuck (see
// stuck), until ctx is done. A tick does not wait for what the one before
// still works on: those sandboxes are locked, and it goes on to the others.
func (n *Node) Run(ctx context.Context) {
	t := time.NewTicker(n.cfg.TickInterval)
	defer t.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	starting := make(chan struct{}, 1) // one tick at a time hands out the work
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			select {
			case starting <- struct{}{}:
				wg.Add(1)
				go func() {
					defer wg.Done()
					if n.gate.is(gateOpen) && n.meter.saveDue() {
						n.meterAll()
					}
					if n.gate.is(gateOpen) {
						n.watchCPUs(ctx, time.Now())
					}
					n.startReap(ctx, &wg)
					<-starting
				}()
			default: // the last tick still waits for a place
			}
		}
	}
}

// reapParallel bounds the sandboxes that the reaper works on at once: one that
// takes long to hibernate does not hold up the others, and only a few write a
// whole disk at a time.
const reapParallel = 4

// reap is one tick of the reaper, until it is done with every sandbox.
func (n *Node) reap(ctx context.Context) {
	var wg sync.WaitGroup
	n.startReap(ctx, &wg)
	wg.Wait()
}

// startReap starts reapOne for each sandbox that no operation holds, at most
// reapParallel at once on the node, and returns once each one has started.
func (n *Node) startReap(ctx context.Context, wg *sync.WaitGroup) {
	n.mu.Lock()
	es := make([]*entry, 0, len(n.sbx))
	for _, e := range n.sbx {
		es = append(es, e)
	}
	n.mu.Unlock()
	for _, e := range es {
		// The place first: a sandbox waiting for one stays free for requests.
		select {
		case n.reaping <- struct{}{}:
		case <-ctx.Done():
			return
		}
		if !e.op.TryLock() {
			<-n.reaping
			continue // a lifecycle operation is running: not idle
		}
		if n.moves.of(e.id) != nil {
			e.op.Unlock()
			<-n.reaping
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-n.reaping }()
			defer e.op.Unlock()
			n.reapOne(ctx, e)
		}()
	}
}

// pauseAfter is how long e may be idle before it is paused; 0 = for ever. One
// to be deleted for being idle has to be paused first, so its node's default
// doesn't get to delay that.
func (n *Node) pauseAfter(e *entry) time.Duration {
	return heldIdle(e.guard.IdlePause, n.pauseUnheld(e))
}

// heldIdle is d within what the owner may have.
func heldIdle(p *proto.IdlePause, d time.Duration) time.Duration {
	if p == nil {
		return d
	}
	sec := int((d + time.Second - 1) / time.Second)
	if held := p.Hold(sec); held != sec {
		return time.Duration(held) * time.Second
	}
	return d
}

func (n *Node) pauseUnheld(e *entry) time.Duration {
	switch own := e.idle.IdlePauseSec; {
	case own > 0:
		return time.Duration(own) * time.Second
	case own == proto.NeverPause:
		return 0
	}
	d := max(n.cfg.IdleTimeout, 0)
	if del := time.Duration(e.idle.IdleDeleteSec) * time.Second; del > 0 && (d == 0 || del < d) {
		return del
	}
	return d
}

// silence is how long a guest has not told the reaper its status. Each question
// holds the sandbox's lock and one of the reapParallel places until it times
// out, so they get rarer, up to maxSilencePause apart. Guarded by entry.op.
type silence struct {
	since, next time.Time
	pause       time.Duration
}

const maxSilencePause = time.Minute

// grow notes that a question asked at the time asked had no answer by now, and
// reports whether it was the first one.
func (s *silence) grow(asked, now time.Time) (first bool) {
	if first = s.since.IsZero(); first {
		s.since = asked
	}
	s.pause = min(max(2*s.pause, 2*time.Second), maxSilencePause)
	s.next = now.Add(s.pause)
	return first
}

func (n *Node) reapOne(ctx context.Context, e *entry) {
	if err := n.checkEnded(e); err != nil {
		if err := n.destroyLocked(ctx, e); err != nil {
			n.log.WarnContext(ctx, "sandbox that ended is still in the runtime", "sandbox", e.id, "err", err)
		}
		return
	}
	now := time.Now()
	switch e.state.get() {
	case proto.StateRunning:
		if !e.suspendedAt.IsZero() { // its pause failed
			if err := n.pauseSuspended(ctx, e); err != nil {
				n.log.ErrorContext(ctx, "a sandbox of a suspended owner still runs", "sandbox", e.id, "err", err)
				return
			}
			n.keep(e)
			return
		}
		if e.pausedBy == proto.PausedByUser {
			n.pauseAgain(ctx, e)
			return
		}
		if n.sleep.on() {
			n.pauseToSleep(ctx, e)
			return
		}
		if n.endRun(ctx, e, now) {
			return
		}
		if n.tendRun(ctx, e, now) {
			return
		}
		n.tendRevert(ctx, e, now)
		n.trimNowAndThen(ctx, e)
		d := n.pauseAfter(e)
		// Also when it isn't idle yet: it notes when the last one ended.
		if e.leases.active(e, now) {
			return
		}
		if d == 0 || now.Sub(time.Unix(0, max(e.lastActive.Load(), e.aheadAt))) < d {
			return
		}
		// The guest doesn't count a request that is still on its way there.
		if e.open.Load() > 0 {
			e.busyAt.Store(now.UnixNano())
			return
		}
		if now.Before(e.silence.next) {
			return
		}
		sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		st, err := e.guestCli.Status(sctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if e.silence.grow(now, time.Now()) {
				n.log.WarnContext(ctx, "auto-pause: the guest does not answer, so it stays running; is it out of memory?", "sandbox", e.id, "err", err)
			}
			return
		}
		if !e.silence.since.IsZero() {
			n.log.InfoContext(ctx, "auto-pause: the guest answers again", "sandbox", e.id, "after", now.Sub(e.silence.since).Round(time.Second))
			e.silence = silence{}
		}
		// in_flight counts streaming execs and file transfers; background
		// counts detached processes (dev servers, watchers).
		if st.InFlight > 0 || st.Background > 0 {
			e.busyAt.Store(now.UnixNano())
			return
		}
		// Work that ended just now may go on: a service that restarts, to update
		// itself, is away for a moment.
		if now.Sub(e.idleSince()) < d {
			return
		}
		n.revertIdle(ctx, e, st, now)
		if n.trimFirst(ctx, e) {
			return // a later tick pauses it
		}
		if err := n.pauseLocked(ctx, e); err != nil {
			n.log.WarnContext(ctx, "auto-pause failed", "sandbox", e.id, "err", err)
			return
		}
		e.setPausedBy(proto.PausedByIdle)
		n.keep(e)
		n.tell(ctx, e, proto.EventSandboxPaused, proto.PausedByIdle)
		n.log.InfoContext(ctx, "auto-paused", "sandbox", e.id)
	case proto.StatePaused:
		if !n.hibernates() || e.clock.unread || now.Sub(e.pausedAt) < n.cfg.HibernateAfter && !n.sleep.on() {
			return
		}
		// Destroy breaks the connections of open requests, while a resume lets
		// them finish. Not for ever: a forgotten one would keep the memory.
		if e.open.Load() > 0 && now.Sub(e.pausedAt) < n.openGrace && !n.sleep.on() {
			return
		}
		if n.records != nil && n.records.err != nil {
			return // logged by New: nobody could resume it after a restart
		}
		// The whole of it, with its logs: the snapshot (node.hibernate), the end of
		// the VM, the record.
		var span *telemetry.Span
		ctx, span = telemetry.Start(ctx, "node.hibernation", sandboxAttr(e.id), telemetry.String("safepit.runtime", n.cfg.Runtime.Name()))
		defer span.End()
		if e.manifest == nil {
			store, err := n.storeToSleep(ctx, e)
			if err == errNoKeyYet {
				return // it was logged, and the next tick asks again
			}
			if err != nil {
				n.log.WarnContext(ctx, "hibernate: no key for the snapshot", "sandbox", e.id, "err", err)
				return
			}
			if err := n.beginHibernation(e); err != nil {
				n.log.WarnContext(ctx, "hibernate: state directory", "sandbox", e.id, "err", err)
				return
			}
			m, err := n.hibernateSnapshot(ctx, e, store)
			if err != nil {
				n.log.WarnContext(ctx, "hibernate: snapshot failed", "sandbox", e.id, "err", err)
				return
			}
			e.manifest = m
		}
		if err := n.recordHibernation(ctx, e); err != nil {
			n.log.WarnContext(ctx, "hibernate: the sandbox stays paused, its record can't be saved", "sandbox", e.id, "err", err)
			return
		}
		// The snapshot stays good while the sandbox is paused: when only this
		// step fails, the next tick tries just this step again.
		if err := n.cfg.Runtime.Destroy(ctx, e.vm()); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			n.log.WarnContext(ctx, "hibernate: destroy failed", "sandbox", e.id, "err", err)
			return
		}
		e.state.set(proto.StateHibernated)
		n.noteStored(ctx, e)
		n.saveHistory(e)
		n.tell(ctx, e, proto.EventSandboxStopped, e.pauseReason())
		if err := n.unkeep(e); err != nil {
			n.log.WarnContext(ctx, "hibernate: the running record is still there", "sandbox", e.id, "err", err)
		}
		n.log.InfoContext(ctx, "hibernated", "sandbox", e.id)
	case proto.StateHibernated:
		if e.stored.Load() == 0 {
			n.noteStored(ctx, e)
		}
		if err := n.clearLeftover(ctx, e); err != nil {
			n.log.WarnContext(ctx, "sandbox that failed to resume is still in the runtime", "sandbox", e.id, "err", err)
		}
		// Only after a failed resume whose record could not be put back.
		if err := n.recordHibernation(ctx, e); err != nil {
			n.log.WarnContext(ctx, "a hibernated sandbox has no record", "sandbox", e.id, "err", err)
		}
		n.saveHistory(e)
	case proto.StateError: // see stuck
		if e.unusable() != "" {
			return
		}
		if err := n.destroyLocked(ctx, e); err != nil {
			n.log.WarnContext(ctx, "sandbox still in the runtime", "sandbox", e.id, "err", err)
		}
	}
}

// ReadyVMs reports on the VMs that wait for the next creates; false when this
// node keeps none. They are no sandboxes: nothing else counts or lists them.
func (n *Node) ReadyVMs() (runtime.ReadyStats, bool) {
	if rt, ok := n.cfg.Runtime.(interface {
		ReadyVMs() (runtime.ReadyStats, bool)
	}); ok {
		return rt.ReadyVMs()
	}
	return runtime.ReadyStats{}, false
}

// ---- HTTP API ----

// Handler serves the internal API.
func (n *Node) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/info", func(w http.ResponseWriter, r *http.Request) {
		info := map[string]any{
			"id": n.cfg.ID, "runtime": n.cfg.Runtime.Name(), "capacity": n.cfg.Capacity,
			"sandboxes": n.Count(), "version": version.Version,
		}
		if ready, ok := n.ReadyVMs(); ok {
			info["ready_vms"] = ready
		}
		if res := n.resources(); res != nil {
			info["resources"] = res
		}
		// A runtime that needs no files for its templates doesn't have it.
		if rt, ok := n.cfg.Runtime.(interface{ Templates() ([]string, error) }); ok {
			if names, err := rt.Templates(); err == nil {
				info["templates"] = names
			}
		}
		writeJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("GET /internal/v1/held", n.handleHeld)
	n.snapshotRoutes(mux)
	mux.HandleFunc("GET /internal/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, n.List())
	})
	mux.HandleFunc("POST /internal/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeCreateRequest
		// Twice what a client may send the gateway: the sessions come on top.
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		s, err := n.Create(r.Context(), req)
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("GET /internal/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		s, err := n.Get(r.PathValue("id"))
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("DELETE /internal/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := n.Destroy(r.Context(), r.PathValue("id")); err != nil {
			n.reply(w, r, nil, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/expire-idle", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeExpireIdleRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		switch err := n.ExpireIdle(r.Context(), r.PathValue("id"), time.Duration(req.IdleSec)*time.Second); {
		case errors.Is(err, errNotIdle):
			writeErr(w, http.StatusConflict, err)
		case err != nil:
			n.reply(w, r, nil, err)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/pause", func(w http.ResponseWriter, r *http.Request) {
		s, err := n.Pause(r.Context(), r.PathValue("id"))
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		s, err := n.Resume(r.Context(), r.PathValue("id"))
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("PUT /internal/v1/sandboxes/{id}/suspension", func(w http.ResponseWriter, r *http.Request) {
		s, err := n.Suspend(r.Context(), r.PathValue("id"))
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("DELETE /internal/v1/sandboxes/{id}/suspension", func(w http.ResponseWriter, r *http.Request) {
		s, err := n.Unsuspend(r.Context(), r.PathValue("id"))
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("PUT /internal/v1/sandboxes/{id}/guard", n.handleGuard)
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/wake-ahead", func(w http.ResponseWriter, r *http.Request) {
		s, err := n.WakeAhead(r.Context(), r.PathValue("id"), r.URL.Query().Get("asked") == "1")
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("GET /internal/v1/sandboxes/{id}/history", n.handleExecHistory)
	mux.HandleFunc("GET /internal/v1/sandboxes/{id}/history/{exec}/output", n.handleExecOutput)
	mux.HandleFunc("GET /internal/v1/sandboxes/{id}/egress/blocked", n.handleEgressBlocked)
	mux.HandleFunc("PUT /internal/v1/sandboxes/{id}/leases/{lease}", n.handlePutLease)
	mux.HandleFunc("DELETE /internal/v1/sandboxes/{id}/leases/{lease}", n.handleDeleteLease)
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/rebuild", func(w http.ResponseWriter, r *http.Request) {
		var req proto.RebuildRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		s, err := n.Rebuild(r.PathValue("id"), req)
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("PATCH /internal/v1/sandboxes/{id}", n.handleResize)
	mux.HandleFunc("POST /internal/v1/sandboxes/restore", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeRestoreRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		s, err := n.RestoreSnapshot(r.Context(), req)
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("GET /internal/v1/spaces", n.handleSpaces)
	mux.HandleFunc("DELETE /internal/v1/spaces/{id}", n.handleDeleteSpace)
	mux.HandleFunc("DELETE /internal/v1/snapshots", func(w http.ResponseWriter, r *http.Request) {
		prefix := r.URL.Query().Get("prefix")
		if prefix == "" {
			writeErr(w, http.StatusBadRequest, errors.New("prefix is required"))
			return
		}
		if rest, ok := strings.CutPrefix(prefix, "sandboxes/"); ok {
			if id, _, _ := strings.Cut(rest, "/"); n.moves.of(id) != nil {
				n.reply(w, r, nil, errMoving)
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if err := n.DeleteSnapshotPrefix(ctx, prefix); err != nil {
			n.reply(w, r, nil, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/snapshot", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeSnapshotRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil || req.NewID == "" {
			writeErr(w, http.StatusBadRequest, errors.New("new_id is required"))
			return
		}
		res, err := n.SnapshotForForkAs(r.Context(), r.PathValue("id"), req)
		n.reply(w, r, res, err)
	})
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/fork", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeForkRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil || req.NewID == "" {
			writeErr(w, http.StatusBadRequest, errors.New("new_id is required"))
			return
		}
		s, err := n.ForkAs(r.Context(), r.PathValue("id"), req)
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("PUT /internal/v1/sandboxes/{id}/egress", func(w http.ResponseWriter, r *http.Request) {
		var p proto.EgressPolicy
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&p); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := n.SetEgress(r.PathValue("id"), p); err != nil {
			n.reply(w, r, nil, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /internal/v1/sandboxes/{id}/auth/{agent}", func(w http.ResponseWriter, r *http.Request) {
		b, err := n.Auth(r.Context(), r.PathValue("id"), r.PathValue("agent"))
		n.replyAuth(w, r, b, err)
	})
	mux.HandleFunc("DELETE /internal/v1/sandboxes/{id}/auth/{agent}", func(w http.ResponseWriter, r *http.Request) {
		n.replyAuth(w, r, nil, n.WipeAuth(r.Context(), r.PathValue("id"), r.PathValue("agent")))
	})
	n.moveRoutes(mux)
	mux.HandleFunc("/internal/v1/sandboxes/{id}/guest/{path...}", n.serveGuest)
	mux.HandleFunc("/internal/v1/sandboxes/{id}/preview/{port}/{path...}", n.servePreview)
	return n.traced(n.auth(n.tracked(n.gated(n.unlessMoving(telemetry.Routed(mux))))))
}

func (n *Node) auth(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !handover.Vouched(r) && !n.acceptNodeToken(r.Header.Get(proto.HeaderNodeToken)) {
			if n.moved() { // it may be a newer one
				n.tracked(n.gate.next).ServeHTTP(w, r)
				return
			}
			writeErr(w, http.StatusUnauthorized, errors.New("bad node token"))
			return
		}
		telemetry.Adopt(r.Context()) // its context is the gateway's
		h.ServeHTTP(w, withActor(r))
	})
}

// acquire makes sure the sandbox is running (auto-resume) and marks activity. One
// that a client paused stays paused: errPausedByUser.
func (n *Node) acquire(ctx context.Context, id string) (*entry, error) {
	e, err := n.acquireLocked(ctx, id)
	if err == nil {
		e.op.Unlock()
	}
	return e, err
}

// acquireLocked is acquire that returns with e.op held.
func (n *Node) acquireLocked(ctx context.Context, id string) (*entry, error) {
	e, err := n.wakeable(ctx, id)
	if err != nil {
		return nil, err
	}
	if e.pausedBy == proto.PausedByUser && e.suspendedAt.IsZero() && e.mayStart() == nil {
		e.op.Unlock()
		return nil, errPausedByUser
	}
	if err := n.ensureRunning(ctx, e); err != nil {
		e.op.Unlock()
		return nil, err
	}
	e.touch()
	e.aheadAt = 0
	return e, nil
}

// maxHandover is how long a request may keep its sandbox locked while it
// connects to the guest: one that doesn't answer must not hold up a delete.
const maxHandover = 2 * time.Second

// openGrace is how long a sandbox stays paused at least, before it hibernates,
// while requests from before the pause are open.
const openGrace = 10 * time.Minute

// acquireFor is acquire for a request to be proxied to the guest: the sandbox
// stays locked until the returned request has its connection there, as a pause
// in between would make it fail. The caller calls done when it is over; until
// then the sandbox is not paused for being idle, nor hibernated within openGrace.
func (n *Node) acquireFor(r *http.Request) (e *entry, req *http.Request, done func(), err error) {
	e, err = n.acquireLocked(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, nil, nil, err
	}
	e.open.Add(1)
	closed := sync.OnceFunc(func() { e.open.Add(-1) })
	unlock := sync.OnceFunc(e.op.Unlock)
	t := time.AfterFunc(maxHandover, unlock)
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { unlock() }}
	return e, r.WithContext(httptrace.WithClientTrace(r.Context(), trace)), func() {
		t.Stop()
		e.touch()
		closed()
		unlock()
	}, nil
}

// guestHeaders are the headers of Safepit in a request that the guest's agent
// reads, beside HeaderPreviewPort, which only the node sets.
var guestHeaders = []string{proto.HeaderStopAfter, proto.HeaderWindow, proto.HeaderLogLimit, proto.HeaderKeepOutput}

// stripOwnHeaders takes every header of Safepit but those in keep out of a
// request for a sandbox, also those of a gateway that is newer than this node:
// they are not for the programs there.
func stripOwnHeaders(h http.Header, keep ...string) {
	for name := range h {
		if len(name) >= len(ownHeaders) && strings.EqualFold(name[:len(ownHeaders)], ownHeaders) && !slices.Contains(keep, http.CanonicalHeaderKey(name)) {
			delete(h, name)
		}
	}
}

const ownHeaders = "X-Safepit-"

// nodeOnly takes out of the answer of a guest what only the node says.
func nodeOnly(h http.Header) {
	h.Del(proto.HeaderMoving)
	h.Del(proto.HeaderNodeFull)
}

func (n *Node) serveGuest(w http.ResponseWriter, r *http.Request) {
	body := execBody(r)
	e, req, done, err := n.acquireFor(r)
	if err != nil {
		n.reply(w, r, nil, err)
		return
	}
	defer done()
	e.called()
	req, closed := e.whileOpen(req, cutWithRun(r))
	defer closed()
	w = noteInput(w, req, e)
	req = leaves(req, true)
	rec := n.recordExec(e, body, byIn(r.Context()))
	rec.traceExec(telemetry.SpanFrom(r.Context()))
	defer rec.finish()
	path := "/" + r.PathValue("path")
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "guest"
			pr.Out.URL.Path = path
			pr.Out.URL.RawPath = ""
			pr.Out.Host = "guest"
			stripOwnHeaders(pr.Out.Header, guestHeaders...)
		},
		Transport:     e.guestRT,
		FlushInterval: -1,
		BufferPool:    &transport.Buffers,
		ModifyResponse: func(resp *http.Response) error {
			if err := transport.CheckStatus(resp); err != nil {
				return err
			}
			nodeOnly(resp.Header)
			rec.answer(resp)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			n.unreachable(w, r, e.id, done, err)
		},
	}
	transport.FullDuplex(w)
	if path == "/v1/pty" {
		w = transport.Unsent(w)
	}
	defer n.noticeEnd(r, e.id, done)
	rp.ServeHTTP(w, req)
}

// previewHost is the host of guestRT for previews.
const previewHost = "preview"

func (n *Node) servePreview(w http.ResponseWriter, r *http.Request) {
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port <= 0 || port > 65535 {
		writeErr(w, http.StatusBadRequest, errors.New("bad port"))
		return
	}
	began := func() {}
	if browser := r.Header.Get(proto.HeaderPreviewBrowser); browser != "" {
		// Before the sandbox is acquired: until a request has its connection to the
		// guest it holds the sandbox's lock, and everybody else up.
		if began, err = n.pages.enter(r.Context(), r.PathValue("id")+" "+strconv.Itoa(port)+" "+browser); err != nil {
			return // the client is gone
		}
		defer began()
	}
	e, req, done, err := n.acquireFor(r)
	if errors.As(err, new(*noStartError)) {
		// Why is for the owner, and this may be anybody.
		writeErr(w, http.StatusForbidden, errors.New("this sandbox sleeps and can't be started now"))
		return
	}
	if err != nil {
		n.reply(w, r, nil, err)
		return
	}
	defer done()
	req, closed := e.whileOpen(req, true)
	defer closed()
	req = leaves(req, true)
	path, rawPath := "/"+r.PathValue("path"), ""
	if h := r.Header.Get(proto.HeaderPreviewPath); strings.HasPrefix(h, "/") {
		if p, err := url.PathUnescape(h); err == nil {
			path, rawPath = p, h
		}
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = &url.URL{Scheme: "http", Host: previewHost, Path: path, RawPath: rawPath, RawQuery: pr.In.URL.RawQuery}
			pr.Out.Host = pr.In.Host
			stripOwnHeaders(pr.Out.Header)
			pr.Out.Header.Set(proto.HeaderPreviewPort, strconv.Itoa(port))
		},
		Transport:     e.guestRT,
		FlushInterval: -1,
		BufferPool:    &transport.Buffers,
		ModifyResponse: func(resp *http.Response) error {
			began()
			nodeOnly(resp.Header)
			return transport.CheckStatus(resp)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			n.unreachable(w, r, e.id, done, err)
		},
	}
	transport.FullDuplex(w)
	defer n.noticeEnd(r, e.id, done)
	rp.ServeHTTP(w, req)
}

// publicError is a failure whose text the client may see: it says what to do
// and nothing about the host.
type publicError string

func (e publicError) Error() string { return string(e) }

// conflictError is a publicError about what the sandbox is, or the snapshot:
// trying again changes nothing.
type conflictError string

func (e conflictError) Error() string { return string(e) }

func (n *Node) reply(w http.ResponseWriter, r *http.Request, v any, err error) {
	var pub publicError
	var slow *runtime.StartTimeoutError
	var noTemplate *runtime.NoTemplateError
	var gone *goneError
	var badKeep *keepError
	var badSize *sizeError
	var conflict conflictError
	var noRun runError
	var move *moveError
	var noStart *noStartError
	switch {
	case errors.Is(err, errMoved):
		n.gate.next.ServeHTTP(w, handover.Vouch(r))
	case err == nil:
		writeJSON(w, http.StatusOK, v)
	case errors.Is(err, errMoving):
		w.Header().Set(proto.HeaderMoving, "1")
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, proto.Error{Error: err.Error(), Code: proto.CodeMoving})
	case errors.Is(err, errNobodySays):
		w.Header().Set("Retry-After", "1")
		writeErr(w, http.StatusServiceUnavailable, errNobodySays)
	case nodeFull(err):
		if errors.Is(err, errNoRoomToWake) {
			w.Header().Set(proto.HeaderNodeFull, "1")
		}
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, proto.Error{Error: err.Error(), Code: proto.CodeNodeFull})
	case errors.As(err, &move):
		writeJSON(w, http.StatusConflict, proto.Error{Error: move.Error(), Code: move.code})
	case errors.As(err, &gone):
		writeErr(w, http.StatusGone, gone)
	case errors.Is(err, runtime.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case errors.Is(err, errAllSleep):
		w.Header().Set("Retry-After", "10")
		writeErr(w, http.StatusServiceUnavailable, err)
	case errors.Is(err, errSuspended):
		writeJSON(w, http.StatusForbidden, proto.Error{Error: err.Error(), Code: proto.CodeOwnerSuspended})
	case errors.As(err, &noStart):
		writeJSON(w, http.StatusForbidden, proto.Error{Error: noStart.why.Message, Code: noStart.why.Code, URL: noStart.why.URL, Blocked: true})
	case errors.Is(err, errPausedByUser):
		writeJSON(w, http.StatusConflict, proto.Error{Error: err.Error(), Code: proto.CodeSandboxPaused})
	case errors.Is(err, errRebuilding), errors.Is(err, errNoRebuild), errors.Is(err, errNoResize):
		writeErr(w, http.StatusConflict, err)
	case errors.As(err, &badSize):
		writeErr(w, http.StatusBadRequest, badSize)
	case errors.As(err, &conflict):
		writeErr(w, http.StatusConflict, conflict)
	case errors.As(err, &noRun):
		writeJSON(w, http.StatusUnprocessableEntity, proto.Error{Error: noRun.Error(), Code: proto.CodeRunFailed})
	case errors.As(err, &badKeep):
		writeErr(w, http.StatusBadRequest, badKeep)
	case errors.Is(err, runtime.ErrNotImplemented):
		writeErr(w, http.StatusNotImplemented, err)
	case errors.Is(err, snapshot.ErrNotFound), errors.Is(err, errNoExec):
		writeErr(w, http.StatusNotFound, err)
	case errors.As(err, &pub):
		writeErr(w, http.StatusInternalServerError, pub)
	case errors.As(err, &noTemplate):
		writeErr(w, http.StatusInternalServerError, n.internalError(r, noTemplate.Error(), err))
	case errors.As(err, &slow):
		// Nothing about the host, and the log has the rest under the same ref.
		writeErr(w, http.StatusGatewayTimeout, n.internalError(r, slow.Error()+
			": the machine may be busy, try again (its operator can raise --boot-timeout)", err))
	default:
		writeErr(w, http.StatusInternalServerError, n.internalError(r, "internal error", err))
	}
}

// internalError logs err and returns what goes out instead: msg and the
// reference to find it by. The gateway passes the node's answers on to the
// client, so host paths and addresses stay here.
func (n *Node) internalError(r *http.Request, msg string, err error) error {
	if errors.Is(err, context.Canceled) { // the client left
		return errors.New(msg)
	}
	b := make([]byte, 6)
	rand.Read(b)
	ref := hex.EncodeToString(b)
	n.log.Error("request failed", "ref", ref, "method", r.Method, "path", r.URL.Path, "err", err)
	return fmt.Errorf("%s (ref %s)", msg, ref)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, proto.Error{Error: err.Error()})
}

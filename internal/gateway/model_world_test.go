package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The surroundings of the gateways under test in model_test.go: a store that
// fails on demand, nodes that hold sandboxes in a map, and replicas that can be
// killed in the middle of a request.

// fullStore is what the gateway uses of a store (memory and SQL have it all).
type fullStore interface {
	store.Store
	store.ReplicaStore
	store.LeaseStore
	store.SandboxQuotaStore
	store.RateLimitStore
	store.NodeRouteStore
	store.SettingsStore
	store.JoinTokenStore
	store.NodeTokenStore
	store.NodeHeartbeatStore
	CreateTemplateIfAbsent(ctx context.Context, t store.Template) error
}

// ---- faults ----

type faultMode int

const (
	storeErrBefore   faultMode = iota // the call fails and did nothing
	storeErrAfter                     // the call fails, but its effect stays
	storeCancel                       // the client goes away at this call
	storeRun                          // another operation runs before this call
	storeKillBefore                   // the gateway process dies at this call
	storeKillAfter                    // ... right after its effect
	node500                           // the node answers 500 and did nothing
	nodeDropBefore                    // the connection breaks, the node did nothing
	nodeDropAfter                     // the connection breaks after the effect
	nodeCancelBefore                  // the client goes away, the node did nothing
	nodeCancelAfter                   // the client goes away after the effect
	nodeRunBefore                     // another operation runs before the effect
	nodeRunAfter                      // another operation runs after the effect
	faultModes
)

var faultNames = [faultModes]string{"store error", "store error after the effect", "client gone at a store call",
	"interleaved at a store call", "killed before a store call", "killed after a store call", "node 500", "node drops",
	"node drops after the effect", "client gone before the node acts", "client gone after the node acted",
	"interleaved before the node acts", "interleaved after the node acted"}

func (m faultMode) onStore() bool { return m <= storeKillAfter }
func (m faultMode) runs() bool    { return m == storeRun || m == nodeRunBefore || m == nodeRunAfter }

// fault happens once, at the k-th store or node call of a request.
type fault struct {
	mode   faultMode
	k      int
	mu     sync.Mutex
	fired  bool
	cancel context.CancelFunc // the client goes away
	run    func()             // the interleaved operation
	ran    chan struct{}      // closed when it is over
}

// tick counts one call and reports whether the fault happens at it.
func (f *fault) tick() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fired {
		return false
	}
	f.k--
	f.fired = f.k < 0
	return f.fired
}

func (f *fault) done() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fired
}

// wait returns when the interleaved operation is over. A node that goes down
// inside its own request breaks the connection, so the answer comes first.
func (f *fault) wait() {
	if f != nil && f.mode.runs() && f.done() {
		<-f.ran
	}
}

// leave makes the client go away and waits until the server side saw it.
func (f *fault) leave(ctx context.Context) {
	if f.cancel == nil {
		return // the reaper has no client
	}
	f.cancel()
	select {
	case <-ctx.Done():
	case <-time.After(300 * time.Millisecond): // detached from the request on purpose
	}
}

// errChaos must never reach a client.
var errChaos = errors.New("chaos: disk of 10.9.8.7 is on fire")

type requestMark struct{}

// chaosStore is the store of one replica. A fault counts the calls made by
// requests, by the checks of what a node holds, and by the reaper; the loops
// that keep the replica's own rows are left alone. When the process is "dead"
// nothing it does reaches the store: the goroutine that tries ends there.
type chaosStore struct {
	fullStore
	dead  atomic.Bool
	fault atomic.Pointer[fault]
}

func chaosDo[T any](c *chaosStore, ctx context.Context, always bool, call func(context.Context) (T, error)) (T, error) {
	var zero T
	counted := always || ctx.Value(requestMark{}) != nil
	if c.dead.Load() {
		if counted {
			runtime.Goexit()
		}
		return zero, errChaos
	}
	f := c.fault.Load()
	if f == nil || !counted || f.mode == storeRun && ctx.Value(requestMark{}) == nil || !f.tick() {
		return call(ctx)
	}
	switch f.mode {
	case storeErrBefore:
		return zero, errChaos
	case storeErrAfter:
		call(ctx)
		return zero, errChaos
	case storeCancel:
		f.leave(ctx)
	case storeRun:
		f.run()
	case storeKillBefore:
		c.dead.Store(true)
		runtime.Goexit()
	case storeKillAfter:
		call(ctx)
		c.dead.Store(true)
		runtime.Goexit()
	}
	return call(ctx)
}

func chaosErr(c *chaosStore, ctx context.Context, always bool, call func(context.Context) error) error {
	_, err := chaosDo(c, ctx, always, func(ctx context.Context) (struct{}, error) { return struct{}{}, call(ctx) })
	return err
}

func (c *chaosStore) LookupAPIKey(ctx context.Context, hash string) (store.APIKey, error) {
	return chaosDo(c, ctx, true, func(ctx context.Context) (store.APIKey, error) { return c.fullStore.LookupAPIKey(ctx, hash) })
}
func (c *chaosStore) GetAPIKey(ctx context.Context, id string) (store.APIKey, error) {
	return chaosDo(c, ctx, true, func(ctx context.Context) (store.APIKey, error) { return c.fullStore.GetAPIKey(ctx, id) })
}
func (c *chaosStore) GetNode(ctx context.Context, id string) (store.Node, error) {
	return chaosDo(c, ctx, false, func(ctx context.Context) (store.Node, error) { return c.fullStore.GetNode(ctx, id) })
}
func (c *chaosStore) ListNodes(ctx context.Context) ([]store.Node, error) {
	return chaosDo(c, ctx, false, c.fullStore.ListNodes)
}
func (c *chaosStore) UpsertNode(ctx context.Context, n store.Node) error {
	return chaosErr(c, ctx, true, func(ctx context.Context) error { return c.fullStore.UpsertNode(ctx, n) })
}
func (c *chaosStore) UpsertNodeIfNotRevoked(ctx context.Context, n, read store.Node) (bool, error) {
	return chaosDo(c, ctx, false, func(ctx context.Context) (bool, error) { return c.fullStore.UpsertNodeIfNotRevoked(ctx, n, read) })
}
func (c *chaosStore) ClearNodeTokenRotation(ctx context.Context, id string) error {
	return chaosErr(c, ctx, true, func(ctx context.Context) error { return c.fullStore.ClearNodeTokenRotation(ctx, id) })
}
func (c *chaosStore) ConsumeJoinToken(ctx context.Context, hash string, now time.Time) (store.JoinToken, error) {
	return chaosDo(c, ctx, true, func(ctx context.Context) (store.JoinToken, error) {
		return c.fullStore.ConsumeJoinToken(ctx, hash, now)
	})
}
func (c *chaosStore) GetJoinTokenByHash(ctx context.Context, hash string) (store.JoinToken, error) {
	return chaosDo(c, ctx, true, func(ctx context.Context) (store.JoinToken, error) { return c.fullStore.GetJoinTokenByHash(ctx, hash) })
}
func (c *chaosStore) GetTemplate(ctx context.Context, id string) (store.Template, error) {
	return chaosDo(c, ctx, false, func(ctx context.Context) (store.Template, error) { return c.fullStore.GetTemplate(ctx, id) })
}
func (c *chaosStore) CreateSandboxWithQuota(ctx context.Context, sb store.Sandbox, q store.Quota) error {
	return chaosErr(c, ctx, true, func(ctx context.Context) error { return c.fullStore.CreateSandboxWithQuota(ctx, sb, q) })
}
func (c *chaosStore) GetSandbox(ctx context.Context, id string) (store.Sandbox, error) {
	return chaosDo(c, ctx, true, func(ctx context.Context) (store.Sandbox, error) { return c.fullStore.GetSandbox(ctx, id) })
}
func (c *chaosStore) UpdateSandbox(ctx context.Context, sb store.Sandbox, evs ...store.Event) error {
	return chaosErr(c, ctx, true, func(ctx context.Context) error { return c.fullStore.UpdateSandbox(ctx, sb, evs...) })
}
func (c *chaosStore) RecordSandbox(ctx context.Context, sb store.Sandbox, use store.UsageEvent, evs ...store.Event) error {
	return chaosErr(c, ctx, true, func(ctx context.Context) error { return c.fullStore.RecordSandbox(ctx, sb, use, evs...) })
}
func (c *chaosStore) ListSandboxes(ctx context.Context, owner string) ([]store.Sandbox, error) {
	return chaosDo(c, ctx, true, func(ctx context.Context) ([]store.Sandbox, error) { return c.fullStore.ListSandboxes(ctx, owner) })
}
func (c *chaosStore) ListSandboxPage(ctx context.Context, q store.SandboxPage) ([]store.Sandbox, error) {
	return chaosDo(c, ctx, true, func(ctx context.Context) ([]store.Sandbox, error) { return c.fullStore.ListSandboxPage(ctx, q) })
}
func (c *chaosStore) ListNodeSandboxes(ctx context.Context, node string) ([]store.Sandbox, error) {
	return chaosDo(c, ctx, true, func(ctx context.Context) ([]store.Sandbox, error) { return c.fullStore.ListNodeSandboxes(ctx, node) })
}
func (c *chaosStore) CountSandboxesByNode(ctx context.Context) (map[string]int, error) {
	return chaosDo(c, ctx, true, c.fullStore.CountSandboxesByNode)
}
func (c *chaosStore) DeleteSandbox(ctx context.Context, id string, evs ...store.Event) error {
	return chaosErr(c, ctx, true, func(ctx context.Context) error { return c.fullStore.DeleteSandbox(ctx, id, evs...) })
}
func (c *chaosStore) EndSandbox(ctx context.Context, id string, end store.SandboxEnd, evs ...store.Event) error {
	return chaosErr(c, ctx, true, func(ctx context.Context) error { return c.fullStore.EndSandbox(ctx, id, end, evs...) })
}
func (c *chaosStore) MarkSandboxLost(ctx context.Context, id, reason string, evs ...store.Event) (bool, error) {
	return chaosDo(c, ctx, true, func(ctx context.Context) (bool, error) { return c.fullStore.MarkSandboxLost(ctx, id, reason, evs...) })
}
func (c *chaosStore) AppendUsage(ctx context.Context, e store.UsageEvent) error {
	return chaosErr(c, ctx, true, func(ctx context.Context) error { return c.fullStore.AppendUsage(ctx, e) })
}

// The replica's own rows: not counted, but gone when the process is dead.
func (c *chaosStore) RegisterReplica(ctx context.Context, r store.Replica, stale time.Time) error {
	return chaosErr(c, ctx, false, func(ctx context.Context) error { return c.fullStore.RegisterReplica(ctx, r, stale) })
}
func (c *chaosStore) HeartbeatReplica(ctx context.Context, id string, at time.Time) error {
	return chaosErr(c, ctx, false, func(ctx context.Context) error { return c.fullStore.HeartbeatReplica(ctx, id, at) })
}
func (c *chaosStore) DeleteReplica(ctx context.Context, id string) error {
	return chaosErr(c, ctx, false, func(ctx context.Context) error { return c.fullStore.DeleteReplica(ctx, id) })
}
func (c *chaosStore) AcquireLease(ctx context.Context, name, holder string, ttl time.Duration, now time.Time) (bool, error) {
	return chaosDo(c, ctx, false, func(ctx context.Context) (bool, error) { return c.fullStore.AcquireLease(ctx, name, holder, ttl, now) })
}
func (c *chaosStore) RenewLease(ctx context.Context, name, holder string, ttl time.Duration, now time.Time) (bool, error) {
	return chaosDo(c, ctx, false, func(ctx context.Context) (bool, error) { return c.fullStore.RenewLease(ctx, name, holder, ttl, now) })
}
func (c *chaosStore) ReleaseLease(ctx context.Context, name, holder string) error {
	return chaosErr(c, ctx, false, func(ctx context.Context) error { return c.fullStore.ReleaseLease(ctx, name, holder) })
}
func (c *chaosStore) ReplaceNodeRoutes(ctx context.Context, id string, routes map[string]int, now time.Time) error {
	return chaosErr(c, ctx, false, func(ctx context.Context) error { return c.fullStore.ReplaceNodeRoutes(ctx, id, routes, now) })
}
func (c *chaosStore) DeleteNodeRoutes(ctx context.Context, id string) error {
	return chaosErr(c, ctx, false, func(ctx context.Context) error { return c.fullStore.DeleteNodeRoutes(ctx, id) })
}
func (c *chaosStore) ListNodeRoutes(ctx context.Context, node, not string, live, route time.Time) ([]store.Replica, error) {
	return chaosDo(c, ctx, false, func(ctx context.Context) ([]store.Replica, error) {
		return c.fullStore.ListNodeRoutes(ctx, node, not, live, route)
	})
}

// ---- nodes ----

// modelNode is a node: sandboxes in a map, behind the same internal API as
// internal/node. n1 and n2 are called directly, n3 opens tunnels.
type modelNode struct {
	w        *world
	id       string
	tunnel   bool
	capacity int
	addr     string // direct: kept over a restart

	mu     sync.Mutex
	token  string // what it presents
	prev   string // still accepted, as the real node does
	sbs    map[string]string
	ever   map[string]bool
	lost   map[string]bool // gone without a delete that succeeded
	seen   []string        // sandbox ids of the calls since the last step
	srv    *http.Server
	parked *pipeListener // tunnel: connections the gateway took

	// Known to the model only.
	issued []string        // every token it was given
	dead   map[string]bool // those that must not work any more
	synced bool            // the gateway's row has its token
	stop   chan struct{}
	loops  sync.WaitGroup
}

func (n *modelNode) accepts(tok string) bool {
	return tok != "" && (tok == n.token || tok == n.prev)
}

func (n *modelNode) held() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	ids := []string{}
	for id := range n.sbs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// forget notes that the node no longer has id although no delete of it
// succeeded; forgot tells it.
func (n *modelNode) forget(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lost[id] = true
}

func (n *modelNode) forgot(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lost[id]
}

func (n *modelNode) has(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.sbs[id] != ""
}

func (n *modelNode) up() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.tunnel || n.srv != nil
}

func (n *modelNode) currentToken() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.token
}

// adopt takes a new token, as after a register or a rotation.
func (n *modelNode) adopt(tok string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.prev, n.token = n.token, tok
	n.issued = append(n.issued, tok)
}

// freeNodeAddr picks an address below the ports the system hands out (from
// 32768 on Linux, 49152 on macOS). A node that is down leaves its port free:
// one of those would go to the next test server that asks for any port, in
// this package or one tested beside it, and that server would answer for the
// node.
func freeNodeAddr() string {
	for {
		addr := fmt.Sprintf("127.0.0.1:%d", 20000+rand.IntN(12000))
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return addr
		}
		c.Close() // something of this machine listens there
	}
}

// start listens on the node's address (direct nodes).
func (n *modelNode) start() error {
	addr := n.addr
	var ln net.Listener
	var err error
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if n.addr == "" {
			addr = freeNodeAddr()
		}
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		if time.Now().After(end) {
			return fmt.Errorf("harness: node %s cannot listen again: %w", n.id, err)
		}
	}
	srv := &http.Server{Handler: n, ErrorLog: n.w.httpLog}
	n.mu.Lock()
	n.addr, n.srv = ln.Addr().String(), srv
	n.mu.Unlock()
	go srv.Serve(ln)
	return nil
}

func (n *modelNode) down() {
	n.mu.Lock()
	srv := n.srv
	n.srv = nil
	n.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
}

// tunnelLoop keeps one connection parked at a live replica.
func (n *modelNode) tunnelLoop() {
	defer n.loops.Done()
	for {
		select {
		case <-n.stop:
			return
		default:
		}
		if err := n.tunnelOnce(); err != nil {
			select {
			case <-n.stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
}

func (n *modelNode) tunnelOnce() error {
	rep := n.w.tunnelHome()
	tok := n.currentToken()
	if rep == nil || tok == "" {
		return errors.New("nowhere to connect")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := rep.front.dial(ctx, "", "")
	if err != nil {
		return err
	}
	handed := make(chan struct{})
	defer close(handed)
	go func() { // the node stops, or gave the connection away
		select {
		case <-n.stop:
			c.Close()
		case <-handed:
		}
	}()
	fmt.Fprintf(c, "GET /internal/v1/nodes/%s/tunnel HTTP/1.1\r\nHost: api.test.local\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", n.id, tok, tunnelUpgrade)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		c.Close()
		return fmt.Errorf("tunnel refused: %v", err)
	}
	if _, err := br.ReadByte(); err != nil { // the gateway takes it with one byte
		c.Close()
		return err
	}
	select {
	case n.parked.conns <- &bufConn{Conn: c, r: br}:
	case <-n.stop:
		c.Close()
	}
	return nil
}

func (n *modelNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) { writeJSON(w, code, proto.Error{Error: msg}) }
	n.mu.Lock()
	ok := n.accepts(r.Header.Get(proto.HeaderNodeToken))
	n.mu.Unlock()
	if !ok {
		fail(http.StatusUnauthorized, "bad node token")
		return
	}
	body, _ := io.ReadAll(r.Body)
	var in struct {
		ID             string `json:"id"`
		NewID          string `json:"new_id"`
		ManifestPrefix string `json:"manifest_prefix"`
	}
	json.Unmarshal(body, &in)
	path := strings.Split(strings.TrimPrefix(r.URL.Path, "/internal/v1/"), "/")
	id, op := in.ID, ""
	if len(path) > 1 && path[1] != "restore" {
		id = path[1]
	}
	if len(path) > 2 {
		op = path[2]
	}
	if id != "" {
		n.mu.Lock()
		n.seen = append(n.seen, id)
		n.mu.Unlock()
	}

	f := n.w.nodeFault.Load()
	if f != nil && (f.mode.runs() && path[0] == "held" || !f.tick()) {
		f = nil // the check of what a node holds runs beside the request
	}
	if f != nil {
		switch f.mode {
		case node500:
			fail(http.StatusInternalServerError, "the node failed")
			return
		case nodeDropBefore:
			panic(http.ErrAbortHandler)
		case nodeCancelBefore:
			f.leave(r.Context())
			panic(http.ErrAbortHandler)
		case nodeRunBefore:
			f.run()
		}
	}
	code, out := n.act(r.Method, path, id, op, in.NewID, in.ManifestPrefix, r.URL.Query())
	if f != nil {
		switch f.mode {
		case nodeDropAfter:
			panic(http.ErrAbortHandler)
		case nodeCancelAfter:
			f.leave(r.Context())
		case nodeRunAfter:
			f.run()
		}
	}
	if out == nil {
		w.WriteHeader(code)
		return
	}
	writeJSON(w, code, out)
}

func (n *modelNode) act(method string, path []string, id, op, newID, prefix string, q url.Values) (int, any) {
	n.mu.Lock()
	defer n.mu.Unlock()
	view := func(id string) proto.NodeSandbox {
		return proto.NodeSandbox{ID: id, State: n.sbs[id], Runtime: "fake", EgressBytesIn: 3, EgressBytesOut: 4}
	}
	start := func(id string) (int, any) {
		if n.sbs[id] != "" {
			return http.StatusConflict, proto.Error{Error: "already exists"}
		}
		n.sbs[id], n.ever[id] = proto.StateRunning, true
		return http.StatusCreated, view(id)
	}
	switch {
	case path[0] == "held":
		ids := []string{}
		for id := range n.sbs {
			ids = append(ids, id)
		}
		return http.StatusOK, proto.HeldSandboxes{SandboxIDs: &ids}
	case path[0] == "snapshots":
		n.w.snapshots.Delete(q.Get("prefix"))
		return http.StatusNoContent, nil
	case path[0] != "sandboxes":
		return http.StatusNotFound, proto.Error{Error: "no such route"}
	case len(path) == 1:
		return start(id)
	case path[1] == "restore":
		if _, ok := n.w.snapshots.Load(prefix); !ok {
			return http.StatusNotFound, proto.Error{Error: "no such snapshot"}
		}
		return start(id)
	}
	if n.sbs[id] == "" {
		return http.StatusNotFound, proto.Error{Error: "sandbox not found"}
	}
	switch op {
	case "":
		if method == http.MethodDelete {
			delete(n.sbs, id)
			return http.StatusNoContent, nil
		}
		return http.StatusOK, view(id)
	case "pause":
		n.sbs[id] = proto.StatePaused
		return http.StatusOK, view(id)
	case "resume":
		n.sbs[id] = proto.StateRunning
		return http.StatusOK, view(id)
	case "fork":
		return start(newID)
	case "snapshot":
		p := "sandboxes/" + newID + "/fork/"
		n.w.snapshots.Store(p, true)
		return http.StatusOK, proto.NodeSnapshotResponse{ManifestPrefix: p}
	case "egress":
		return http.StatusNoContent, nil
	case "guest", "preview":
		n.sbs[id] = proto.StateRunning // a paused one wakes up
		return http.StatusOK, map[string]any{"exit_code": 0}
	}
	return http.StatusNotFound, proto.Error{Error: "no such route"}
}

// ---- replicas ----

type replica struct {
	*Server
	st       *chaosStore
	front    *pipeListener
	http     *http.Server
	client   *http.Client
	inflight atomic.Int32
	down     bool // closed by the harness
}

type worldKind int

const (
	memoryWorld worldKind = iota
	sqliteWorld
	haWorld
	worldKinds
)

func (k worldKind) String() string { return [...]string{"memory", "SQLite", "2 replicas on SQLite"}[k] }

const (
	modelStaticJoin = "static-join-secret"
	modelQuota      = 4
)

// world is one run of a sequence: gateways, nodes, and what the model knows.
type world struct {
	kind      worldKind
	dir       string
	raw       fullStore // the same data, with no faults
	repMu     sync.Mutex
	reps      []*replica
	starts    int
	home      atomic.Int32 // the replica n3 connects to
	nodes     []*modelNode
	nodeFault atomic.Pointer[fault]
	snapshots sync.Map
	logs      *syncBuffer
	httpLog   *log.Logger

	model
}

func newWorld(kind worldKind) (w *world, err error) {
	w = &world{kind: kind, logs: &syncBuffer{}, model: newModel()}
	w.httpLog = log.New(w.logs, "", 0)
	defer func() {
		if err != nil {
			w.close()
		}
	}()
	if w.dir, err = os.MkdirTemp("", "spm"); err != nil {
		return w, err
	}
	if kind == memoryWorld {
		w.raw = store.NewMemory()
	} else if w.raw, err = store.OpenSQLite(filepath.Join(w.dir, "s.db")); err != nil {
		return w, err
	}
	n := 1
	if kind == haWorld {
		n = 2
	}
	w.reps = make([]*replica, n)
	for i := range w.reps {
		if err := w.startReplica(i); err != nil {
			return w, err
		}
	}
	for i, n := range []*modelNode{{id: "n1"}, {id: "n2", capacity: 3}, {id: "n3", tunnel: true, capacity: 6}} {
		n.w, n.sbs, n.ever, n.lost, n.dead = w, map[string]string{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
		n.stop = make(chan struct{})
		w.nodes = append(w.nodes, n)
		if n.tunnel {
			n.parked = newPipeListener()
			n.srv = &http.Server{Handler: n, ErrorLog: w.httpLog}
			go n.srv.Serve(n.parked)
			for range 3 {
				n.loops.Add(1)
				go n.tunnelLoop()
			}
		} else if err := n.start(); err != nil {
			return w, err
		}
		if err := w.cleanRegister(w.nodes[i]); err != nil {
			return w, err
		}
	}
	return w, w.quiesce()
}

func (w *world) startReplica(i int) error {
	st := w.raw
	if w.kind != memoryWorld {
		s, err := store.OpenSQLite(filepath.Join(w.dir, "s.db"))
		if err != nil {
			return err
		}
		st = s
	}
	w.starts++
	rep := &replica{st: &chaosStore{fullStore: st}, front: newPipeListener()}
	cfg := Config{
		Store: rep.st, ReaperInterval: -1, Domain: "test.local", JoinToken: modelStaticJoin,
		PreviewSecret: fuzzPreviewSecret, MaxSandboxesPerOwner: modelQuota,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if w.kind == haWorld {
		cfg.HA, cfg.ClusterSecret = true, "model-cluster-secret-0123456789abcdef"
		cfg.ReplicaID = fmt.Sprintf("r%d", w.starts)
		cfg.RelaySocket = filepath.Join(w.dir, cfg.ReplicaID+".sock")
		ln, err := net.Listen("unix", cfg.RelaySocket)
		if err != nil {
			return fmt.Errorf("harness: %w", err)
		}
		cfg.RelayListener = ln
	}
	srv, err := New(cfg)
	if err != nil {
		return fmt.Errorf("harness: %w", err)
	}
	rep.Server = srv
	h := rep.Handler()
	rep.http = &http.Server{ErrorLog: w.httpLog, Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/tunnel") {
			rep.inflight.Add(1)
			defer rep.inflight.Add(-1)
			r = r.WithContext(context.WithValue(r.Context(), requestMark{}, true))
		}
		h.ServeHTTP(rw, r)
	})}
	go rep.http.Serve(rep.front)
	rep.client = &http.Client{
		CheckRedirect: noRedirect,
		Transport:     &http.Transport{DialContext: rep.front.dial, DisableKeepAlives: true},
	}
	w.repMu.Lock()
	w.reps[i] = rep
	w.repMu.Unlock()
	return nil
}

// stopReplica closes a replica; after a kill its store is dead already, so
// nothing of what Close does reaches the database.
func (w *world) stopReplica(rep *replica) {
	w.repMu.Lock()
	was := rep.down
	rep.down = true
	w.repMu.Unlock()
	if was {
		return
	}
	rep.http.Close()
	rep.Server.Close()
	if w.kind != memoryWorld {
		rep.st.fullStore.Close()
	}
}

// dropIdle closes the pooled connections to a node that went down. A POST sent
// on one before the transport sees it closed is a 502 (it may have run, so
// nothing can repeat it): right, but a race the model cannot foresee.
func (w *world) dropIdle(id string) {
	for _, rep := range w.live() {
		if nc, ok := rep.nodes.get(id); ok {
			nc.client.CloseIdleConnections()
		}
	}
}

func (w *world) live() []*replica {
	w.repMu.Lock()
	defer w.repMu.Unlock()
	var out []*replica
	for _, r := range w.reps {
		if r != nil && !r.down && !r.st.dead.Load() {
			out = append(out, r)
		}
	}
	return out
}

func (w *world) tunnelHome() *replica {
	live := w.live()
	if len(live) == 0 {
		return nil
	}
	return live[int(w.home.Load())%len(live)]
}

func (w *world) close() {
	for _, n := range w.nodes {
		close(n.stop)
		n.down()
	}
	for _, r := range w.reps {
		if r != nil {
			w.stopReplica(r)
		}
	}
	for _, n := range w.nodes {
		n.loops.Wait()
	}
	if w.raw != nil {
		w.raw.Close()
	}
	os.RemoveAll(w.dir)
}

// waitUntil polls cond for a while.
func waitUntil(d time.Duration, cond func() bool) bool {
	for end := time.Now().Add(d); ; time.Sleep(500 * time.Microsecond) {
		if cond() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// quiesce waits until nothing runs in the gateways any more, buries the killed
// ones, and waits until every live replica reaches n3 again.
func (w *world) quiesce() error {
	w.repMu.Lock()
	reps := slices.Clone(w.reps)
	w.repMu.Unlock()
	for _, rep := range reps {
		if rep.down {
			continue
		}
		if !waitUntil(20*time.Second, func() bool {
			rep.heldMu.Lock()
			defer rep.heldMu.Unlock()
			return rep.inflight.Load() == 0 && len(rep.heldChecks) == 0
		}) {
			return fmt.Errorf("a request or a check of the node's sandboxes still runs after 20s (%d in flight)", rep.inflight.Load())
		}
	}
	for _, rep := range reps {
		if rep.st.dead.Load() {
			w.stopReplica(rep)
		}
	}
	if len(w.live()) == 0 {
		if err := w.startReplica(0); err != nil {
			return err
		}
	}
	for _, rep := range w.live() {
		rep.syncNodes() // what its loop does within a second
	}
	ctx := context.Background()
	for _, n := range w.nodes {
		row, err := w.raw.GetNode(ctx, n.id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if !n.tunnel || !rowHasToken(row, n.currentToken()) {
			continue
		}
		for _, rep := range w.live() {
			if _, ok := rep.nodes.get(n.id); !ok && w.kind != haWorld {
				continue // restarted: the node has to register again
			}
			if !waitUntil(10*time.Second, func() bool {
				nc, err := rep.resolveNode(ctx, n.id)
				return err == nil && (nc.pool == nil || len(nc.pool) > 0)
			}) {
				return fmt.Errorf("a live replica does not reach %s after 10s", n.id)
			}
		}
	}
	return nil
}

func rowHasToken(row store.Node, tok string) bool {
	h := store.HashKey(tok)
	return tok != "" && row.State != "revoked" && (row.TokenHash == h || row.PendingTokenHash == h)
}

// reach says how rep gets to a node now: "none", "down", "refused" (the node
// does not know the gateway's token) or "ok".
func (w *world) reach(rep *replica, n *modelNode) string {
	ctx := context.Background()
	row, err := w.raw.GetNode(ctx, n.id)
	if err != nil || row.State == "revoked" || row.TokenHash == "" {
		return "none"
	}
	nc, err := rep.resolveNode(ctx, n.id)
	if err != nil {
		return "none"
	}
	tok := nc.getToken()
	if w.kind == haWorld {
		if tok, err = cluster.Decrypt(rep.clusterSecret, row.TokenEnc); err != nil {
			return "none"
		}
	}
	if !n.up() {
		return "down"
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.accepts(tok) {
		return "refused"
	}
	return "ok"
}

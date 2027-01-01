package node

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/openset"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// A sandbox moves to another node through the snapshot store that both share
// (docs/design/MOVING.md, proto/move.go). It leaves with MoveOut: hibernated, and
// marked. It arrives with MoveIn: marked too, and then recorded. While a node has
// the mark, nobody uses the sandbox there, not even the reaper, whatever restarts:
//
//	<StateDir>/hibernated/<id>.moving
//
// MoveSettle takes the mark away, on the node that keeps the sandbox, or all the
// node has of it with the mark last, on the other. Whatever a node forgets that
// way, it deletes nothing from the store: the snapshot is the other one's.

const (
	markSuffix   = ".moving"
	bundleHeader = "Safepit moving sandbox v1\n"

	// moveGrace is how long MoveOut waits for short requests to end, and for
	// what else happens to the sandbox.
	moveGrace = 5 * time.Second
	// reserveFor is how long a place waits for its sandbox, which the other
	// node hibernates meanwhile.
	reserveFor = 15 * time.Minute
	// leftFor is how long a node says of a sandbox that it moved away, to
	// requests that were on their way here. At most maxLeft of them.
	leftFor = time.Hour
	maxLeft = 1000
	// moveWakeTimeout bounds waking a sandbox after its move.
	moveWakeTimeout = 5 * time.Minute

	maxMoveBody = 64 << 20 // of a bundle: at most the history, the sessions and the environment
	probeName   = "move-probe"
)

// errMoving is what every request to a sandbox gets meanwhile.
const errMoving = publicError("the sandbox is moving to another node: try again")

// moveError is why a move can't be, with its code. The text is for people.
type moveError struct{ code, msg string }

func (e *moveError) Error() string { return e.msg }

func unable(format string, args ...any) error {
	return &moveError{proto.CodeMoveUnable, fmt.Sprintf(format, args...)}
}

func moveBusy(format string, args ...any) error {
	return &moveError{proto.CodeMoveBusy, fmt.Sprintf(format, args...)}
}

const notShared = "the snapshot store of the two nodes is not the same: give both the same --snapshots"

// moveMark is a move that a sandbox of this node is in.
type moveMark struct {
	Move  string `json:"move"`
	To    string `json:"to"` // the node that it goes to
	In    bool   `json:"in,omitempty"`
	State string `json:"state"` // that it had, and gets back

	// done: it is on disk, with the record.
	done atomic.Bool
}

// moves are those of a node. Its lock is the innermost one.
type moves struct {
	mu       sync.Mutex
	marks    map[string]*moveMark       // by sandbox, like the rest
	reserved map[string]moveReservation // places for those that will come
	left     map[string]time.Time       // when it moved away
	open     map[string]*openset.Set    // the requests under way
}

type moveReservation struct {
	Move   string    `json:"move"`
	Until  time.Time `json:"until"`
	Memory int64     `json:"memory"` // 0 for one that stays asleep
	VCPUs  int       `json:"vcpus,omitempty"`
	Disk   int64     `json:"disk"`
}

func (m *moves) of(id string) *moveMark {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.marks[id]
}

// mark puts id under a move, and returns the one that it is in already.
func (m *moves) mark(id string, k *moveMark) (before *moveMark) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if before := m.marks[id]; before != nil {
		return before
	}
	if m.marks == nil {
		m.marks = map[string]*moveMark{}
	}
	m.marks[id] = k
	return nil
}

func (m *moves) unmark(id string, k *moveMark) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.marks[id] == k {
		delete(m.marks, id)
	}
}

// list is HeartbeatRequest.Moves.
func (m *moves) list() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expire()
	out := map[string]string{}
	for id, r := range m.reserved {
		out[id] = r.Move
	}
	for id, k := range m.marks {
		out[id] = k.Move
	}
	return out
}

// arriving are those that this node doesn't have yet.
func (m *moves) arriving() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]bool{}
	for id, k := range m.marks {
		if k.In {
			out[id] = true
		}
	}
	return out
}

// expire drops what is too old. Caller holds m.mu.
func (m *moves) expire() {
	now := time.Now()
	maps.DeleteFunc(m.reserved, func(_ string, r moveReservation) bool { return now.After(r.Until) })
	maps.DeleteFunc(m.left, func(_ string, at time.Time) bool { return now.Sub(at) > leftFor })
}

// places is how many are held, but for the one of id.
func (m *moves) places(id string) (count int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expire()
	for other := range m.reserved {
		if other != id {
			count++
		}
	}
	return count
}

// arrived: id has its place now, whether or not one was held for it.
func (m *moves) arrived(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.reserved, id)
	delete(m.left, id)
}

// unreserve gives back the place that was held for a move.
func (m *moves) unreserve(id, move string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reserved[id].Move == move {
		delete(m.reserved, id)
	}
}

func (m *moves) leave(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expire()
	if m.left == nil {
		m.left = map[string]time.Time{}
	}
	if len(m.left) >= maxLeft {
		var oldest string
		for k, at := range m.left {
			if oldest == "" || at.Before(m.left[oldest]) {
				oldest = k
			}
		}
		delete(m.left, oldest)
	}
	m.left[id] = time.Now()
}

// begin counts a request to a sandbox until done, unless that moves: no request
// is missed by a move that starts at the same time.
func (m *moves) begin(id, kind string) (done func(), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if at, left := m.left[id]; m.marks[id] != nil || left && time.Since(at) <= leftFor {
		return nil, errMoving
	}
	if kind == "" {
		return func() {}, nil
	}
	if m.open == nil {
		m.open = map[string]*openset.Set{}
	}
	s := m.open[id]
	if s == nil {
		s = &openset.Set{}
		m.open[id] = s
	}
	end := s.Begin(kind, false)
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		end()
		if s.Total() == 0 && m.open[id] == s {
			delete(m.open, id)
		}
	}, nil
}

func (m *moves) openOf(id string) map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.open[id]; s != nil {
		return s.Open()
	}
	return map[string]int{}
}

// unlessMoving refuses what is for a sandbox that moves, before anything of the
// request is read, so that the gateway can send it to the other node.
func (n *Node) unlessMoving(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, "/internal/v1/sandboxes/")
		id, what, _ := strings.Cut(path, "/")
		if !ok || id == "" || strings.HasPrefix(what, "move/") {
			h.ServeHTTP(w, r)
			return
		}
		kind, _, _ := nodeRequest(r)
		done, err := n.moves.begin(id, kind)
		if err != nil {
			n.reply(w, r, nil, err)
			return
		}
		defer done()
		h.ServeHTTP(w, r)
	})
}

// openIn is what goes on in e for clients, by kind.
func (n *Node) openIn(e *entry) map[string]int {
	open := n.moves.openOf(e.id)
	if o := int(e.olderOpen.Load()); o > 0 {
		open[openset.Other] += o // of the process that handed over, which doesn't say what
	}
	if e.rebuilding() != nil {
		open[openset.Other]++
	}
	return open
}

// ---- What the other node has to have ----

// moveNeeds is what a node says of a sandbox for another one to compare with
// itself. It has nothing of what is in the sandbox.
type moveNeeds struct {
	Runtime     string           `json:"runtime"`
	Arch        string           `json:"arch"`
	CPUTemplate string           `json:"cpu_template,omitempty"`
	Host        runtime.MoveHost `json:"host"`
	Template    string           `json:"template,omitempty"`
	NoTemplate  bool             `json:"no_template,omitempty"`
	Size        proto.Size       `json:"size"`
	Requires    []string         `json:"requires,omitempty"`
	Format      int              `json:"format"` // of the manifest
	Memory      int64            `json:"memory_bytes"`
	Disk        int64            `json:"disk_bytes"`
	// Probe is a blob that the node just wrote, and its SHA-256.
	Probe    string `json:"probe,omitempty"`
	ProbeSum string `json:"probe_sum,omitempty"`
}

// canMove refuses what can't leave this node. Caller holds e.op, or e is nil for
// what concerns every sandbox.
func (n *Node) canMove(e *entry) (runtime.Mover, error) {
	mover, ok := n.cfg.Runtime.(runtime.Mover)
	switch {
	case !ok:
		return nil, unable("a sandbox of the runtime %s can't move to another node", n.cfg.Runtime.Name())
	case n.cfg.Snapshots == nil:
		return nil, unable("node %s has no snapshot store", n.cfg.ID)
	case n.records == nil:
		return nil, unable("node %s has no data directory of its own", n.cfg.ID)
	case n.records.err != nil:
		return nil, unable("node %s can't read its records; its log says why", n.cfg.ID)
	case e == nil:
		return mover, nil
	case e.unusable() != "":
		return nil, unable("the sandbox can't be used: %s", e.unusable())
	case !validRecordID(e.id):
		return nil, unable("the id of the sandbox can't name a file")
	}
	switch st := e.state.get(); st {
	case proto.StateRunning, proto.StatePaused, proto.StateHibernated:
		return mover, nil
	default:
		return nil, unable("the sandbox is %s", st)
	}
}

// needsOf describes e, which gets state back after the move. sleep is its record in
// the bucket, if it sleeps with one. Caller holds e.op.
func (n *Node) needsOf(ctx context.Context, e *entry, mover runtime.Mover, state, sleep string) (*moveNeeds, error) {
	id := ""
	if e.state.get() != proto.StateHibernated {
		id = e.vm()
	}
	host, err := mover.MoveHost(ctx, id, e.spec)
	var noTemplate *runtime.NoTemplateError
	if err != nil && !errors.As(err, &noTemplate) { // it can go where there is one
		return nil, err
	}
	r, err := n.recordOf(e, e.policy, e.spec)
	if err != nil {
		return nil, err
	}
	r.Sleep = sleep
	if _, err := marshalRecord(r, &r.Requires); err != nil {
		return nil, err
	}
	need := &moveNeeds{
		Runtime: n.cfg.Runtime.Name(), Arch: goruntime.GOARCH, CPUTemplate: n.cpuTemplate(), Host: host,
		Template: e.spec.Template, NoTemplate: e.spec.NoTemplate, Size: e.spec.Size(), Requires: r.Requires,
		Format: snapshot.FormatPacks,
	}
	if key, err := n.sandboxKey(ctx, e.id); err != nil {
		return nil, err
	} else if key != nil {
		need.Format = snapshot.FormatSealed // that it will have
	}
	if state == proto.StateRunning { // else it stays asleep
		need.Memory = e.spec.MemoryBytes()
	}
	need.Disk = e.spec.MemoryBytes() // as for a fork
	if m := e.manifest; m != nil {
		need.Runtime, need.CPUTemplate, need.Format = m.Runtime, m.CPUTemplate, m.Format
		if v := m.FirecrackerVersion; v != "" && v != host.Version {
			need.Host.Version, need.Host.Format = v, ""
		}
		need.Disk = max(e.stored.Load(), 0)
	}
	return need, nil
}

// checkNeeds says why this node can't take a sandbox with these needs, for the
// move id. It holds nothing.
func (n *Node) checkNeeds(ctx context.Context, id string, need *moveNeeds) error {
	mover, err := n.canMove(nil)
	if err != nil {
		return err
	}
	me := "node " + n.cfg.ID
	switch {
	case need.Runtime != n.cfg.Runtime.Name():
		return unable("%s has the runtime %s, and the sandbox is one of %s", me, n.cfg.Runtime.Name(), need.Runtime)
	case need.Arch != goruntime.GOARCH:
		return unable("%s is %s, and the sandbox comes from %s", me, goruntime.GOARCH, need.Arch)
	case need.CPUTemplate != n.cpuTemplate():
		return unable("%s has the CPU template %q, and the sandbox comes from %q", me, n.cpuTemplate(), need.CPUTemplate)
	case need.Format > snapshot.FormatSealed:
		return unable("%s is too old to read the snapshot of the sandbox", me)
	}
	if missing := unknownFields(need.Requires); missing != "" {
		return unable("%s can't take the sandbox: it %s", me, missing)
	}
	host, err := mover.MoveHost(ctx, "", runtime.Spec{ID: id, Template: need.Template, NoTemplate: need.NoTemplate})
	var noTemplate *runtime.NoTemplateError
	if errors.As(err, &noTemplate) {
		return unable("%s can't take the sandbox: %s", me, noTemplate.Error())
	} else if err != nil {
		return err
	}
	if why := mover.FitsMove(host, need.Host); why != "" {
		return unable("%s can't take the sandbox: %s", me, why)
	}
	return n.roomToArrive(id, need)
}

// roomToArrive is roomForAnother for a sandbox that is still elsewhere, beside
// the others that will come.
func (n *Node) roomToArrive(id string, need *moveNeeds) error {
	rt, ok := n.cfg.Runtime.(runtime.Roomer)
	if !ok {
		return nil
	}
	room, err := rt.Room()
	if err != nil {
		return err
	}
	memory, disk := max(need.Memory, 0), max(need.Disk, 0)
	n.moves.mu.Lock()
	n.moves.expire()
	for other, r := range n.moves.reserved {
		if other != id {
			memory += r.Memory
			disk += r.Disk
		}
	}
	n.moves.mu.Unlock()
	if room.DiskBytes < disk+spareDisk {
		return &moveError{proto.CodeMoveFull, fmt.Sprintf("the disk of node %s is too full: it needs %d MiB free, and has %d MiB", n.cfg.ID, (disk+spareDisk)>>20, room.DiskBytes>>20)}
	}
	if need.Memory > 0 && room.MemoryBytes >= 0 && room.MemoryBytes < memory {
		return &moveError{proto.CodeMoveFull, fmt.Sprintf("node %s has too little free memory: it needs %d MiB, and has %d MiB", n.cfg.ID, memory>>20, room.MemoryBytes>>20)}
	}
	return nil
}

func probeKey(id string) string { return "sandboxes/" + id + "/" + probeName }

// probe writes something that nobody can know into the store. It goes with the
// sandbox's other blobs, or with the next one.
func (n *Node) probe(ctx context.Context, id string, need *moveNeeds) error {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	text := hex.EncodeToString(b)
	if _, err := n.cfg.Snapshots.Put(ctx, probeKey(id), strings.NewReader(text)); err != nil {
		return fmt.Errorf("node: move: snapshot store: %w", err)
	}
	sum := sha256.Sum256([]byte(text))
	need.Probe, need.ProbeSum = probeKey(id), hex.EncodeToString(sum[:])
	return nil
}

// checkProbe finds out whether the store of the other node is this one's too.
func (n *Node) checkProbe(ctx context.Context, id string, need *moveNeeds) error {
	if need.Probe != probeKey(id) || need.ProbeSum == "" {
		return unable("the other node wrote nothing to compare the snapshot stores by")
	}
	rc, err := n.cfg.Snapshots.Get(ctx, need.Probe)
	if errors.Is(err, snapshot.ErrNotFound) {
		return unable(notShared)
	}
	var b []byte
	if err == nil {
		defer rc.Close()
		b, err = io.ReadAll(io.LimitReader(rc, 1<<10))
	}
	if err != nil {
		n.log.ErrorContext(ctx, "a move: the snapshot store can't be read", "sandbox", id, "err", err)
		return unable("node %s can't read its snapshot store; its log says why", n.cfg.ID)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != need.ProbeSum {
		return unable(notShared)
	}
	return nil
}

// ---- The calls ----

func checkMove(id, move string) error {
	if !validRecordID(id) || move == "" || len(move) > 128 || strings.ContainsAny(move, "\r\n") {
		return unable("a move needs a sandbox and an id")
	}
	return nil
}

// lockMoving is lock for the calls of a move. It waits for what goes on with the
// sandbox until ctx ends.
func (n *Node) lockMoving(ctx context.Context, id string) (*entry, error) {
	if n.moved() {
		return nil, errMoved
	}
	if err := n.gone(id); err != nil {
		return nil, err
	}
	e, ok := n.get(id)
	if !ok {
		return nil, n.notHere()
	}
	if e.rebuilding() != nil {
		return nil, moveBusy("the sandbox is being rebuilt or restarted")
	}
	if err := e.lockSoon(ctx); err != nil {
		return nil, moveBusy("the sandbox is busy")
	}
	var err error
	switch {
	case e.state.get() == proto.StateDestroyed:
		err = runtime.ErrNotFound
	case n.moved():
		err = errMoved
	case n.isClosing():
		err = errClosing
	default:
		err = n.checkEnded(e)
	}
	if err != nil {
		e.op.Unlock()
		return nil, err
	}
	return e, nil
}

// MoveAsk says whether a sandbox can leave, and what the other node has to have.
func (n *Node) MoveAsk(ctx context.Context, id string, req proto.MoveAsk) (*proto.MoveOffer, error) {
	if err := checkMove(id, req.MoveID); err != nil {
		return nil, err
	}
	if _, err := n.canMove(nil); err != nil {
		return nil, err
	}
	if e, ok := n.get(id); ok && e.state.get() == proto.StateCreating {
		return nil, unable("the sandbox is being created")
	}
	lctx, cancel := context.WithTimeout(ctx, n.moveGrace)
	defer cancel()
	e, err := n.lockMoving(lctx, id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	k := n.moves.of(id)
	if k != nil && (k.In || k.Move != req.MoveID) {
		return nil, unable("the sandbox is in another move")
	}
	mover, err := n.canMove(e)
	if err != nil {
		return nil, err
	}
	offer := &proto.MoveOffer{State: e.state.get(), Open: n.openIn(e)}
	if k != nil {
		offer.State = k.State
	}
	e.nap.mu.Lock()
	sleep := e.nap.id
	e.nap.mu.Unlock()
	need, err := n.needsOf(ctx, e, mover, offer.State, sleep)
	if err != nil {
		return nil, err
	}
	if err := n.probe(ctx, id, need); err != nil {
		return nil, err
	}
	if offer.Needs, err = json.Marshal(need); err != nil {
		return nil, err
	}
	return offer, nil
}

// MoveReserve holds a place for a sandbox that another node offers.
func (n *Node) MoveReserve(ctx context.Context, id string, req proto.MoveReserve) error {
	if err := checkMove(id, req.MoveID); err != nil {
		return err
	}
	var need moveNeeds
	if err := json.Unmarshal(req.Needs, &need); err != nil {
		return unable("node %s doesn't understand what the sandbox needs", n.cfg.ID)
	}
	if k := n.moves.of(id); k != nil && k.In && k.Move == req.MoveID {
		return nil // it is here already
	}
	if n.isLeaving() || n.isClosing() {
		return unable("node %s is stopping", n.cfg.ID)
	}
	if req.Wake {
		need.Memory = proto.RoomOf(0, need.Size.MemoryMiB).MemoryMiB << 20
	}
	if err := n.checkNeeds(ctx, id, &need); err != nil {
		return err
	}
	if err := n.checkProbe(ctx, id, &need); err != nil {
		return err
	}
	res := n.resources()
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, here := n.sbx[id]; here {
		return unable("node %s has a sandbox with this id", n.cfg.ID)
	}
	if n.cfg.Capacity > 0 && len(n.sbx)+n.moves.places(id) >= n.cfg.Capacity {
		return &moveError{proto.CodeMoveFull, "node " + n.cfg.ID + " is full"}
	}
	if need.Memory > 0 && !n.fits(res, id, proto.RoomOf(need.Size.VCPUs, need.Size.MemoryMiB)) {
		return &moveError{proto.CodeMoveFull, "node " + n.cfg.ID + " has no room for a sandbox of this size"}
	}
	n.moves.mu.Lock()
	defer n.moves.mu.Unlock()
	if n.moves.reserved == nil {
		n.moves.reserved = map[string]moveReservation{}
	}
	n.moves.reserved[id] = moveReservation{Move: req.MoveID, Until: time.Now().Add(reserveFor), Memory: need.Memory, VCPUs: need.Size.VCPUs, Disk: need.Disk}
	return nil
}

// moveBundle is what goes to the other node, sealed.
type moveBundle struct {
	Needs  *moveNeeds      `json:"needs"`
	Record json.RawMessage `json:"record"` // a hibernateRecord
	// What a record doesn't have.
	History []proto.ExecOutput  `json:"history,omitempty"`
	Run     *savedRun           `json:"run,omitempty"`
	Guard   *savedGuard         `json:"guard,omitempty"`
	Blocked []proto.BlockedHost `json:"blocked,omitempty"`
}

// bundleFor is what the seal of a bundle authenticates beside its format: it
// opens only for this sandbox, on this node, in this move.
func bundleFor(id, to, move string) string { return id + "\n" + to + "\n" + move }

// MoveOut hibernates a sandbox, marks it and gives it out. After an error it is as
// it was, but with one of the disk after the mark: then only a settle ends it.
func (n *Node) MoveOut(ctx context.Context, id string, req proto.MoveOut) (*proto.MoveBundle, error) {
	if err := checkMove(id, req.MoveID); err != nil {
		return nil, err
	}
	if _, err := n.canMove(nil); err != nil {
		return nil, err
	}
	if len(req.Key) != 32 || req.To == "" || req.To == n.cfg.ID || strings.ContainsAny(req.To, "\r\n") {
		return nil, unable("a move needs another node and a key")
	}
	if _, ok := n.get(id); !ok {
		if err := n.gone(id); err != nil {
			return nil, err
		}
		return nil, n.notHere()
	}
	k := &moveMark{Move: req.MoveID, To: req.To}
	if before := n.moves.mark(id, k); before != nil {
		if before.In || before.Move != req.MoveID || before.To != req.To {
			return nil, unable("the sandbox is in another move")
		}
		// An earlier call: it may still be at it.
		e, err := n.lockMoving(ctx, id)
		if err != nil {
			return nil, err
		}
		defer e.op.Unlock()
		if n.moves.of(id) != before || !before.done.Load() {
			return nil, moveBusy("the move was given up a moment ago")
		}
		return n.sealBundle(ctx, e, before, req.Key)
	}
	out := false
	defer func() {
		if !out {
			n.moves.unmark(id, k)
		}
	}()
	gctx, cancel := context.WithTimeout(ctx, n.moveGrace)
	defer cancel()
	if err := n.awaitQuiet(gctx, id, req.Force); err != nil {
		return nil, err
	}
	// Whoever waits for the lock looks at the mark when it has it.
	lctx, cancel := context.WithTimeout(ctx, n.moveGrace)
	defer cancel()
	e, err := n.lockMoving(lctx, id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	if n.moves.of(id) != k {
		return nil, moveBusy("the move was given up a moment ago")
	}
	if _, err := n.canMove(e); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// From here on the caller may go: the heartbeat tells of the move.
	ctx = context.WithoutCancel(ctx)
	if err := n.sleepToMove(ctx, e, k); err != nil {
		return nil, err
	}
	out = true
	n.log.InfoContext(ctx, "the sandbox moves away", "sandbox", id, "to", req.To, "move", req.MoveID, "was", k.State)
	return n.sealBundle(ctx, e, k, req.Key)
}

// awaitQuiet waits until nothing is open in a sandbox. With force it is enough to
// have waited.
func (n *Node) awaitQuiet(ctx context.Context, id string, force bool) error {
	for wait := time.Millisecond; ; wait = min(2*wait, 50*time.Millisecond) {
		e, ok := n.get(id)
		if !ok {
			return n.notHere()
		}
		open := n.openIn(e)
		if len(open) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			if force {
				return nil
			}
			kinds := slices.Sorted(maps.Keys(open))
			for i, kind := range kinds {
				kinds[i] = fmt.Sprintf("%s: %d", kind, open[kind])
			}
			return moveBusy("something is open in the sandbox (%s)", strings.Join(kinds, ", "))
		case <-time.After(wait):
		}
	}
}

// sleepToMove hibernates e, with its mark. After an error it is as it was.
// Caller holds e.op.
func (n *Node) sleepToMove(ctx context.Context, e *entry, k *moveMark) (err error) {
	state, last, runPause := e.state.get(), e.lastActive.Load(), e.run.pause
	k.State = state
	if state == proto.StateRunning {
		e.hold() // it may have to come back
	}
	// A client doesn't get to know: no events of this pause and of its end.
	copying := e.copying
	e.copying = true
	defer func() { e.copying = copying }()
	defer func() {
		if err == nil {
			return
		}
		e.carried = false
		if state == proto.StateRunning {
			if werr := n.goOn(ctx, e); werr != nil {
				n.log.ErrorContext(ctx, "a sandbox that did not move is asleep", "sandbox", e.id, "err", werr)
			}
			e.heldUntil.Store(0)
			e.lastActive.Store(last)
		} else if state == proto.StateHibernated && !e.recorded {
			if rerr := n.record(e, e.policy, e.spec); rerr != nil {
				n.log.ErrorContext(ctx, "a hibernated sandbox has no record", "sandbox", e.id, "err", rerr)
			}
		}
		if e.state.get() == proto.StatePaused {
			n.keep(e)
		}
		if e.run.pause != runPause {
			e.run.pause = runPause
			n.saveRun(e)
		}
	}()

	if state != proto.StateHibernated && e.manifest == nil {
		if state == proto.StatePaused && len(e.auth) > 0 && !e.authOut {
			// Paused by a node that hibernates nothing: its sessions are in there.
			if err := n.cfg.Runtime.Resume(ctx, e.vm()); err != nil {
				return err
			}
			e.state.set(proto.StateRunning)
		}
		if err := n.pauseWiping(ctx, e, true); err != nil {
			return err
		}
		e.clock.unread = false // they are out now
		store, err := n.storeToSleep(ctx, e)
		if err != nil {
			return err
		}
		if err := n.beginHibernation(e); err != nil {
			return fmt.Errorf("node: hibernation record: %w", err)
		}
		// Not the runtime's Hibernate, which may end the VM before the record is
		// there: a node that is killed now still has it.
		m, err := n.cfg.Runtime.Snapshot(ctx, e.vm(), store, hibernatePrefix(e.id))
		if err != nil {
			return err
		}
		e.manifest = m
	}
	if e.run.pause != runPause { // its command ended, and the pause for that is to come
		e.run.pause = runPause
		n.saveRun(e)
	}
	e.carried = true
	if e.recorded {
		err = n.record(e, e.policy, e.spec)
	} else {
		err = n.recordHibernation(ctx, e)
	}
	if err != nil {
		return fmt.Errorf("node: hibernation record: %w", err)
	}
	if err := n.records.saveMark(e.id, k); err != nil {
		if derr := n.records.dropMark(e.id); derr != nil {
			n.log.ErrorContext(ctx, "the mark of a move that is not one may be back after a restart", "sandbox", e.id, "err", derr)
		}
		return fmt.Errorf("node: mark of a move: %w", err)
	}
	k.done.Store(true)
	n.records.step("move marked")
	if state != proto.StateHibernated {
		if err := n.cfg.Runtime.Destroy(ctx, e.vm()); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			n.log.WarnContext(ctx, "the VM of a sandbox that moves is still there, paused", "sandbox", e.id, "err", err)
			e.leftover = true // the settle tries again
		}
		e.state.set(proto.StateHibernated)
		if err := n.unkeep(e); err != nil {
			n.log.WarnContext(ctx, "a move: the running record is still there", "sandbox", e.id, "err", err)
		}
	}
	n.stopProxy(e)
	e.guestRT.CloseIdleConnections()
	n.noteStored(ctx, e)
	n.saveHistory(e)
	return nil
}

// sealBundle makes the answer of MoveOut. Caller holds e.op.
func (n *Node) sealBundle(ctx context.Context, e *entry, k *moveMark, key []byte) (*proto.MoveBundle, error) {
	r, err := n.recordOf(e, e.policy, e.spec)
	if err != nil {
		return nil, err
	}
	e.nap.mu.Lock()
	r.Sleep, r.SleepAt = e.nap.id, e.nap.at
	e.nap.mu.Unlock()
	b, err := n.bundleOf(ctx, e, r, k.State)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	sealed, err := sealWith(key, bundleHeader, bundleFor(e.id, k.To, k.Move), plain)
	if err != nil {
		return nil, err
	}
	return &proto.MoveBundle{State: k.State, Sealed: sealed}, nil
}

// bundleOf is what another node needs of e, which r is the record of and which gets
// state back there. Caller holds e.op.
func (n *Node) bundleOf(ctx context.Context, e *entry, r *hibernateRecord, state string) (*moveBundle, error) {
	mover, err := n.canMove(e)
	if err != nil {
		return nil, err
	}
	b := moveBundle{Blocked: e.proxy.Blocked(0)}
	if b.Needs, err = n.needsOf(ctx, e, mover, state, r.Sleep); err != nil {
		return nil, err
	}
	if b.Record, err = marshalRecord(r, &r.Requires); err != nil {
		return nil, err
	}
	h := &e.history
	h.mu.Lock()
	runs := h.runs
	if h.saved {
		if runs, err = n.readHistory(e.id); err != nil {
			n.log.WarnContext(ctx, "the exec history of a sandbox that moves is lost", "sandbox", e.id, "err", err)
		}
	}
	b.History, _ = outputs(runs)
	h.mu.Unlock()
	if run := e.run.shown.Load(); run != nil {
		b.Run = &savedRun{Run: *run, Began: e.run.began, Pause: e.run.pause}
	}
	if g := e.guardNow(); g != (savedGuard{}) {
		b.Guard = &g
	}
	return &b, nil
}

// MoveIn takes a sandbox that another node gave out. Nobody can use it before
// MoveSettle.
func (n *Node) MoveIn(ctx context.Context, id string, req proto.MoveIn) error {
	if err := checkMove(id, req.MoveID); err != nil {
		return err
	}
	switch req.State {
	case proto.StateRunning, proto.StatePaused, proto.StateHibernated:
	default:
		return unable("a sandbox that was %q can't move", req.State)
	}
	k := &moveMark{Move: req.MoveID, To: n.cfg.ID, In: true, State: req.State}
	return n.comeIn(ctx, id, k, func() (*moveBundle, error) {
		if len(req.Key) != 32 {
			return nil, unable("a move needs a key")
		}
		plain, err := unsealWith(req.Key, bundleHeader, bundleFor(id, n.cfg.ID, req.MoveID), req.Sealed)
		if err != nil {
			return nil, unable("node %s can't open what the other node gave out: it is damaged, of another version of Safepit or of another move", n.cfg.ID)
		}
		var b moveBundle
		// The error may have some of the content.
		if json.Unmarshal(plain, &b) != nil || b.Needs == nil {
			return nil, unable("what the other node gave out makes no sense to node %s", n.cfg.ID)
		}
		return &b, nil
	})
}

// comeIn makes the sandbox that get describes one of this node, in the move k.
func (n *Node) comeIn(ctx context.Context, id string, k *moveMark, get func() (*moveBundle, error)) (err error) {
	if before := n.moves.mark(id, k); before != nil {
		if !before.In || before.Move != k.Move {
			return unable("the sandbox is in another move")
		}
		e, err := n.lockMoving(ctx, id)
		if err != nil {
			return err
		}
		defer e.op.Unlock()
		if n.moves.of(id) != before || !before.done.Load() {
			return moveBusy("the move was given up a moment ago")
		}
		return nil
	}
	placed := false
	defer func() {
		if err != nil && !placed {
			n.moves.unmark(id, k)
			if _, here := n.get(id); !here {
				n.dropKey(id)
			}
		}
	}()
	b, err := get()
	if err != nil {
		return err
	}
	r, err := parseRecord(id, b.Record)
	if err != nil {
		return unable("node %s can't use the record of the sandbox: %s", n.cfg.ID, err)
	}
	if err := n.checkNeeds(ctx, id, b.Needs); err != nil {
		return err
	}
	if err := n.canRestore(r.Manifest); err != nil {
		return unable("%s", err)
	}
	for _, key := range r.Manifest.Keys() {
		if !strings.HasPrefix(key, "sandboxes/"+id+"/") {
			return unable("the snapshot of the sandbox is not its own")
		}
	}
	if err := n.snapshotExists(ctx, id, r.Manifest); errors.Is(err, snapshot.ErrNotFound) {
		return unable(notShared)
	} else if err != nil {
		return fmt.Errorf("node: move: snapshot store: %w", err)
	}
	if r.Manifest.Run != "" {
		// While the row has the move with this node in it: later nobody may be there
		// to ask, and the sandbox could not wake.
		if key, err := n.sandboxKey(ctx, id); err != nil {
			return err
		} else if key == nil {
			return unable("node %s has no key for the snapshot of the sandbox", n.cfg.ID)
		}
	}

	e, err := n.recordedEntry(id, r)
	if err != nil {
		return unable("the CA of the sandbox's egress proxy can't be read")
	}
	e.proxy.SetBlocked(b.Blocked)
	if b.Run != nil {
		e.run.began, e.run.pause = b.Run.Began, b.Run.Pause
		e.run.shown.Store(&b.Run.Run)
	}
	if g := b.Guard; g != nil {
		if g.CPUUse != nil {
			g.CPUUse.Busy = nil // that was the other node
		}
		n.takeGuard(e, *g)
	}
	for _, o := range b.History {
		e.history.runs = append(e.history.runs, newRun(o))
	}
	e.history.trim()
	e.op.Lock()
	defer e.op.Unlock()
	if k.State == proto.StateRunning || n.moves.awake(id) {
		e.hold()
	}
	switch err := n.place(e); err {
	case nil:
	case errFull, errNoRoom:
		return &moveError{proto.CodeMoveFull, "node " + n.cfg.ID + " is full"}
	case errExists:
		return unable("node %s has a sandbox with this id", n.cfg.ID)
	default:
		return err
	}
	placed = true
	// The mark first: a record without one is a sandbox that may be used.
	err = n.records.saveMark(id, k)
	if err == nil {
		n.records.step("arrival marked")
		if e.run.shown.Load() != nil {
			n.saveRun(e)
		}
		n.saveHistory(e)
		if b.Guard != nil {
			err = n.saveGuard(e)
		}
	}
	if err == nil {
		err = n.record(e, e.policy, e.spec)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("node: record of a move: %w", err), n.forgetMoved(e, k))
	}
	k.done.Store(true)
	n.records.step("arrived")
	n.log.InfoContext(ctx, "a sandbox arrives", "sandbox", id, "move", k.Move)
	return nil
}

// forgetMoved drops all that this node has of a sandbox which is another one's,
// the mark last. It leaves the store alone. Caller holds e.op.
func (n *Node) forgetMoved(e *entry, k *moveMark) error {
	if err := n.clearLeftover(context.Background(), e); err != nil {
		return fmt.Errorf("node: the VM of a sandbox that moved: %w", err)
	}
	if err := n.unkeep(e); err != nil {
		return err
	}
	if err := n.records.forgetMoved(e.id); err != nil {
		return err
	}
	e.recorded = false
	n.dropHistory(e)
	n.dropRun(e)
	n.dropGuard(e)
	n.dropKey(e.id)
	n.records.step("moved away, but for the mark")
	if err := n.records.dropMark(e.id); err != nil {
		return err
	}
	if !k.In {
		n.moves.leave(e.id)
	}
	n.end(e)
	n.free(e)
	n.moves.unmark(e.id, k)
	return nil
}

// MoveSettle ends a move. The sandbox is this node's, and gets back the state
// that it had, or the node forgets it.
func (n *Node) MoveSettle(ctx context.Context, id string, req proto.MoveSettle) (*proto.MoveSettled, error) {
	if err := checkMove(id, req.MoveID); err != nil {
		return nil, err
	}
	n.moves.unreserve(id, req.MoveID)
	if n.records != nil && n.records.err != nil {
		return nil, n.notHere()
	}
	k := n.moves.of(id)
	if k == nil {
		// Settled before, or it never began here.
		if e, ok := n.get(id); ok && n.gone(id) == nil {
			if !req.Yours {
				n.log.ErrorContext(ctx, "a sandbox that is said to be another node's is here, in no move: it stays", "sandbox", id, "move", req.MoveID)
			}
			return &proto.MoveSettled{State: e.state.get()}, nil
		}
		return &proto.MoveSettled{}, nil
	}
	if k.Move != req.MoveID {
		return nil, unable("the sandbox is in another move")
	}
	if e, ok := n.get(id); !ok || e.state.get() == proto.StateDestroyed {
		if !k.done.Load() {
			return nil, moveBusy("the sandbox is arriving at this moment")
		}
		return n.settleUnreadable(id, k, req)
	}
	// One that still hibernates or arrives is waited for.
	e, err := n.lockMoving(ctx, id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	if n.moves.of(id) != k { // it was given up, or somebody else settled it
		if e.state.get() == proto.StateDestroyed {
			return &proto.MoveSettled{}, nil
		}
		return &proto.MoveSettled{State: e.state.get()}, nil
	}
	if !k.done.Load() {
		switch {
		case k.In && !req.Yours: // it did not quite arrive, nor go
		case !k.In && req.Yours: // it did not leave yet, and MoveOut finds out
			n.moves.unmark(id, k)
			return &proto.MoveSettled{State: e.state.get()}, nil
		default:
			return nil, unable("the sandbox has not moved")
		}
	}
	if !req.Yours {
		if err := n.forgetMoved(e, k); err != nil {
			return nil, err
		}
		n.log.InfoContext(ctx, "a sandbox is another node's now", "sandbox", id, "move", req.MoveID)
		return &proto.MoveSettled{}, nil
	}
	if err := n.records.dropMark(id); err != nil {
		return nil, fmt.Errorf("node: mark of a move: %w", err)
	}
	n.records.step("settled")
	n.moves.unmark(id, k) // who comes now waits for the lock
	n.kickSleeps()
	n.log.InfoContext(ctx, "a move ended here", "sandbox", id, "move", req.MoveID)
	out := &proto.MoveSettled{}
	if k.State == proto.StateRunning {
		if err := n.wakeMoved(ctx, e); err != nil {
			n.log.ErrorContext(ctx, "a sandbox does not wake after its move", "sandbox", id, "err", err)
			out.Error = shownError(err)
		}
		e.heldUntil.Store(0)
	} else {
		n.noteStored(context.WithoutCancel(ctx), e)
	}
	out.State = e.state.get()
	return out, nil
}

// wakeMoved is ensureRunning for a sandbox that ran before its move. For its
// clients and its idle time nothing happened. Caller holds e.op.
func (n *Node) wakeMoved(ctx context.Context, e *entry) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveWakeTimeout)
	defer cancel()
	last := e.lastActive.Load()
	e.copying = true
	err := n.goOn(ctx, e)
	e.copying = false
	if err != nil {
		if e.state.get() == proto.StateHibernated {
			n.noteStored(ctx, e)
			n.tell(ctx, e, proto.EventSandboxStopped, e.pauseReason())
		}
		return err
	}
	e.lastActive.Store(last)
	return nil
}

// settleUnreadable settles a move of a sandbox whose record this process could
// not read.
func (n *Node) settleUnreadable(id string, k *moveMark, req proto.MoveSettle) (*proto.MoveSettled, error) {
	if req.Yours {
		return nil, unable("node %s can't read the record of the sandbox; its log says why", n.cfg.ID)
	}
	e := n.newEntry(id, nil) // a name for the files
	e.op.Lock()
	defer e.op.Unlock()
	for _, path := range []string{n.records.historyPath(id), n.runPath(id), n.guardPath(id)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	if err := n.forgetMoved(e, k); err != nil {
		return nil, err
	}
	return &proto.MoveSettled{}, nil
}

// ---- On disk ----

// saveMark writes the mark of a move, which holds once it returns nil.
func (s *hibernateStore) saveMark(id string, k *moveMark) error {
	b, err := json.Marshal(k)
	if err != nil {
		return err
	}
	return writeDurable(s.path(id, markSuffix), b, os.Rename)
}

func (s *hibernateStore) dropMark(id string) error { return s.remove(id, markSuffix) }

// forgetMoved removes the record of a sandbox that is another node's. Its mark as
// one with a bad snapshot goes first: a next start would delete the snapshot.
func (s *hibernateStore) forgetMoved(id string) error {
	return errors.Join(s.remove(id, staleSuffix), s.remove(id, recordSuffix))
}

func (s *hibernateStore) remove(id, suffix string) error {
	if err := os.Remove(s.path(id, suffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncDir(s.dir)
}

// loadMoves reads the marks before anything else is looked at, and returns the
// sandboxes whose snapshots are not this node's to delete. A mark without a
// record is of one that did not quite arrive, or that is gone but for the mark.
func (n *Node) loadMoves(records []string) (keep map[string]bool) {
	keep = map[string]bool{}
	if n.cfg.From != nil {
		n.moves.takeOver(n.cfg.From.State.Moves)
	}
	entries, err := os.ReadDir(n.records.dir)
	if err != nil { // it was just read
		n.log.Error("can't look for moves under way", "err", err)
	}
	for _, f := range entries {
		id, ok := strings.CutSuffix(f.Name(), markSuffix)
		if !ok || !validRecordID(id) {
			continue
		}
		keep[id] = true
		if !slices.Contains(records, id) {
			n.ownLater(func() {
				if err := errors.Join(n.records.forgetMoved(id), n.records.dropMark(id)); err != nil {
					n.log.Warn("could not remove the mark of a move", "sandbox", id, "err", err)
				}
			})
			continue
		}
		k := &moveMark{}
		k.done.Store(true)
		b, err := os.ReadFile(filepath.Join(n.records.dir, f.Name()))
		if err == nil {
			err = json.Unmarshal(b, k)
		}
		if err != nil {
			// Nobody can use it, as nobody can say whose it is.
			n.log.Error("the mark of a move can't be read: the sandbox stays asleep", "sandbox", id, "err", err)
		}
		n.moves.mark(id, k)
	}
	return keep
}

// ---- A new process of the node ----

// HandoverMoves is what a new process of the node doesn't find on disk.
type HandoverMoves struct {
	Reserved map[string]moveReservation `json:"reserved,omitempty"`
	Left     map[string]time.Time       `json:"left,omitempty"`
}

func (m *moves) handOver() HandoverMoves {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expire()
	return HandoverMoves{Reserved: maps.Clone(m.reserved), Left: maps.Clone(m.left)}
}

func (m *moves) takeOver(h HandoverMoves) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reserved, m.left = h.Reserved, h.Left
}

// ---- HTTP ----

func (n *Node) moveRoutes(mux *http.ServeMux) {
	moveRoute(n, mux, "ask", n.MoveAsk)
	moveRoute(n, mux, "reserve", func(ctx context.Context, id string, req proto.MoveReserve) (struct{}, error) {
		return struct{}{}, n.MoveReserve(ctx, id, req)
	})
	moveRoute(n, mux, "out", n.MoveOut)
	moveRoute(n, mux, "in", func(ctx context.Context, id string, req proto.MoveIn) (struct{}, error) {
		return struct{}{}, n.MoveIn(ctx, id, req)
	})
	moveRoute(n, mux, "settle", n.MoveSettle)
	moveRoute(n, mux, "take", n.MoveTake)
	moveRoute(n, mux, "forget", func(ctx context.Context, id string, req proto.MoveForget) (struct{}, error) {
		return struct{}{}, n.MoveForget(ctx, id, req)
	})
}

func moveRoute[Q, A any](n *Node, mux *http.ServeMux, step string, do func(context.Context, string, Q) (A, error)) {
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/move/"+step, func(w http.ResponseWriter, r *http.Request) {
		var req Q
		if err := json.NewDecoder(io.LimitReader(r.Body, maxMoveBody)).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, errors.New("the body of the call makes no sense")) // it may have a key
			return
		}
		a, err := do(r.Context(), r.PathValue("id"), req)
		n.reply(w, r, a, err)
	})
}

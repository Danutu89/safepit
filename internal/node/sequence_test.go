package node

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// Sequences of operations on a node, with a failure, a caller that leaves or a
// crash at any step of any of them, checked after each operation against a
// model of what the node must have. A sequence is a string of bytes, seqOpLen
// per operation: FuzzSequence takes them from the fuzzer, TestSequences from a
// seed that it prints when something is wrong.
//
//	go test ./internal/node -run TestSequences -seq.time 20m
//	go test ./internal/node -run TestSequences -seq.seed 123

var (
	seqSeed = flag.Uint64("seq.seed", 0, "run only the sequence with this seed")
	seqTime = flag.Duration("seq.time", 0, "how long to run random sequences (default: a few of them)")
)

const (
	seqOpLen    = 4
	seqCapacity = 3
)

var seqIDs = []string{"sb-a", "sb-b", "sb-c", "sb-d"}

type faultKind int

const (
	noFault    faultKind = iota
	failBefore           // the step fails and does nothing
	failAfter            // the step is done, and says that it failed
	callerGone           // the caller's context ends at this step
	crash                // the process dies at this step
)

var faultNames = []string{"", "fails", "fails after its effect", "caller leaves", "crash"}

// fault hits the n-th step of an operation, and all those after it if it lasts.
type fault struct {
	kind  faultKind
	n     int
	lasts bool
}

// seqSafepit is what the model knows of a sandbox.
type seqSandbox struct {
	acked  map[string]bool // written, and the node said so
	maybe  map[string]bool // may be there
	secret string
	policy proto.EgressPolicy
	byUser bool // a client paused it, so only a resume wakes it
}

type seq struct {
	t    testing.TB
	dir  string
	disk hostDisk
	priv bool

	h   *seqHost
	n   *Node
	sbx map[string]*seqSandbox

	// The operation under way.
	fault  fault
	step   int
	hit    bool   // the fault happened
	cut    string // the sandbox whose pause or resume the fault met
	cancel context.CancelFunc
	dead   bool
	after  hostDisk // the disk at the crash

	// dirty: the node could not delete what the sandbox had in the store, and
	// may leave it there for the next start.
	dirty map[string]bool

	// stuck: failed to start or deleted, and not out of the runtime yet.
	stuck map[string]bool

	late map[string]bool // runs although a client paused it

	lives, tokens int
	trace         []string
}

func (s *seq) logf(format string, args ...any) {
	s.trace = append(s.trace, fmt.Sprintf(format, args...))
}

func (s *seq) fatalf(format string, args ...any) {
	s.t.Helper()
	trace := s.trace
	if len(trace) > 400 {
		trace = trace[len(trace)-400:]
	}
	s.t.Fatalf("%s\nafter:\n%s", fmt.Sprintf(format, args...), strings.Join(trace, "\n"))
}

func (s *seq) newDisk() hostDisk {
	s.lives++
	base := filepath.Join(s.dir, fmt.Sprint(s.lives))
	return hostDisk{filepath.Join(base, "state"), filepath.Join(base, "snaps")}
}

func (s *seq) copyDisk() hostDisk {
	d := s.newDisk()
	for from, to := range map[string]string{s.disk.state: d.state, s.disk.snaps: d.snaps} {
		if err := os.CopyFS(to, os.DirFS(from)); err != nil {
			s.t.Fatal(err)
		}
	}
	return d
}

// at is seqHost.at. One goroutine at a time runs a node's operation here, and
// the guest's answers are awaited by it.
func (s *seq) at(ctx context.Context, step, id string) (after bool, err error) {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	if s.dead {
		return false, errDead
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.step++
	s.logf("    %d %s %s", s.step, step, id)
	if s.fault.kind == noFault || s.step < s.fault.n || s.step > s.fault.n && !s.fault.lasts {
		return false, nil
	}
	s.hit = true
	switch s.fault.kind {
	case callerGone:
		s.cancel()
		return false, ctx.Err()
	case crash:
		s.die()
		return false, errDead
	}
	s.logf("      %s", faultNames[s.fault.kind])
	if step == "delete" || step == "list" || step == "removetree" {
		s.dirty[id] = true
	}
	return s.fault.kind == failAfter, errInjected
}

func (s *seq) die() {
	s.logf("      crash")
	s.after = s.copyDisk()
	s.dead = true
}

// atRecord is hibernateStore.atStep: only a crash can happen there.
func (s *seq) atRecord(step string) {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	if s.dead {
		return
	}
	s.step++
	s.logf("    %d record: %s", s.step, step)
	if s.fault.kind == crash && s.step == s.fault.n {
		s.hit = true
		s.die()
	}
}

// start starts a process on s.disk.
func (s *seq) start() {
	h := newSeqHost()
	if s.h != nil {
		h.ledger = s.h.ledger
	}
	h.at = s.at
	s.h = h
	s.dead = false
	for _, d := range []string{s.disk.state, s.disk.snaps} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			s.t.Fatal(err)
		}
	}
	disk, err := snapshot.NewDisk(s.disk.snaps)
	if err != nil {
		s.t.Fatal(err)
	}
	s.n = New(Config{
		ID: "n1", Runtime: seqRuntime{s.h}, Snapshots: seqStore{disk, s.h}, Capacity: seqCapacity,
		IdleTimeout: time.Nanosecond, HibernateAfter: time.Nanosecond,
		StateDir: s.disk.state, SnapshotsPrivate: s.priv,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	s.n.records.atStep = s.atRecord
	s.n.retellAfter = 0
}

// bury ends a process that is dead for the model.
func (s *seq) bury() {
	s.fault = fault{}
	s.h.mu.Lock()
	s.dead = false
	s.h.mu.Unlock()
	s.n.records.atStep = nil
	s.n.Close()
	seqRuntime{s.h}.Close()
	os.RemoveAll(filepath.Dir(s.disk.state))
}

// recorded lists the sandboxes that must survive a crash now.
func (s *seq) recorded() map[string]bool {
	out := map[string]bool{}
	for id, e := range s.n.sbx {
		if e.recorded {
			out[id] = true
		}
	}
	return out
}

func seqPolicy(b byte, tag string) proto.EgressPolicy {
	return proto.EgressPolicy{
		AllowDomains: []string{tag + ".example.com"},
		Credentials:  []proto.Credential{{Domain: tag + ".example.com", Header: "Authorization", Value: "cred-" + tag}},
		InterceptTLS: b&1 == 1,
	}
}

// runSequence runs the operations in ops.
func runSequence(t testing.TB, dir string, ops []byte) {
	s := &seq{t: t, dir: dir, priv: true, sbx: map[string]*seqSandbox{}, dirty: map[string]bool{}, late: map[string]bool{}, cancel: func() {}}
	if len(ops) > 0 {
		s.priv = ops[0]&1 == 0
		ops = ops[1:]
	}
	s.disk = s.newDisk()
	s.start()
	for ; len(ops) >= seqOpLen; ops = ops[seqOpLen:] {
		s.one([seqOpLen]byte(ops))
	}
	// Whatever happened, a stop without failures leaves nothing behind.
	s.begin(fault{})
	s.restart("last stop")
	s.begin(fault{})
	for id := range s.sbx {
		s.do("destroy", id, func(ctx context.Context) error { return s.n.Destroy(ctx, id) })
		delete(s.sbx, id)
	}
	s.check()
	s.bury()
}

func (s *seq) begin(f fault) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	s.fault, s.step, s.hit, s.cancel = f, 0, false, cancel
	return ctx
}

// do runs one operation. Without a fault it must succeed, or fail with one of
// the allowed messages.
func (s *seq) do(name, id string, f func(ctx context.Context) error, allowed ...string) error {
	flt := s.fault
	s.logf("%s %s (fault: %q at %d, lasts %v)", name, id, faultNames[flt.kind], flt.n, flt.lasts)
	ctx := s.begin(flt)
	defer s.cancel()
	done := make(chan error, 1)
	go func() { done <- f(ctx) }()
	var err error
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		buf := make([]byte, 1<<20)
		s.fatalf("%s %s hangs\n%s", name, id, buf[:goruntime.Stack(buf, true)])
	}
	s.logf("  = %v", err)
	if err != nil && !s.hit && !slices.ContainsFunc(allowed, func(a string) bool { return strings.Contains(err.Error(), a) }) {
		s.fatalf("%s %s failed although nothing went wrong: %v", name, id, err)
	}
	return err
}

// guest sends a request to a sandbox's agent through the node's API.
func (s *seq) guest(ctx context.Context, method, id, path string, out any) error {
	r := httptest.NewRequestWithContext(ctx, method, "/internal/v1/sandboxes/"+id+"/guest"+path, strings.NewReader("x"))
	w := httptest.NewRecorder()
	s.n.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		return fmt.Errorf("status %d: %s", w.Code, w.Body)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(w.Body.Bytes(), out)
}

func (s *seq) list(ctx context.Context, id string) (map[string]bool, error) {
	var files []proto.FileEntry
	err := s.guest(ctx, "GET", id, "/v1/files/list?path=/", &files)
	got := map[string]bool{}
	for _, f := range files {
		got[f.Name] = true
	}
	return got, err
}

// checkData compares what a sandbox has with what was written in it.
func (s *seq) checkData(id string, got map[string]bool) {
	m := s.sbx[id]
	for f := range m.acked {
		if !got[f] {
			s.fatalf("%s lost %s", id, f)
		}
	}
	for f := range got {
		if !m.acked[f] && !m.maybe[f] {
			s.fatalf("%s has %s, which was never written in it", id, f)
		}
	}
	// What was uncertain isn't any more.
	m.acked, m.maybe = maps.Clone(got), map[string]bool{}
}

// checkTold says whether the guest knows who it is, after an operation that
// reached it without failures.
func (s *seq) checkTold(id string) {
	e, vm := s.n.sbx[id], s.h.vm(id)
	if vm == nil {
		s.fatalf("%s answered and has no VM", id)
	}
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if want := guestEnvFor(e); !maps.Equal(vm.env, want) {
		s.fatalf("the guest of %s has the environment %v, want %v", id, vm.env, want)
	}
	if e.policy.Intercepts() && vm.ca != string(e.proxy.CACertPEM()) {
		s.fatalf("the guest of %s does not trust its proxy's CA", id)
	}
}

func (s *seq) one(b [seqOpLen]byte) {
	id := seqIDs[int(b[1])%len(seqIDs)]
	other := seqIDs[int(b[1]>>2)%len(seqIDs)]
	f := fault{n: int(b[2])%24 + 1, lasts: b[3]&0x80 != 0}
	if k := faultKind(b[3] & 0x0f); k <= crash {
		f.kind = k
	}
	survivors := s.recorded() // of a crash during this operation
	s.fault, s.cut = f, ""

	m := s.sbx[id]
	notHere := []string{}
	if s.stuck[id] {
		notHere = append(notHere, "sandbox is error")
	}
	if m == nil {
		notHere = append(notHere, runtime.ErrNotFound.Error())
	}
	// What a call to a sandbox may answer, and must when a client paused it.
	notCalled := notHere
	if m != nil && m.byUser {
		notCalled = append(slices.Clone(notHere), proto.CodeSandboxPaused)
	}
	called := func(err error) {
		if err == nil && m.byUser {
			s.fatalf("a call reached %s, which a client had paused", id)
		}
	}
	newSandbox := func(from *seqSandbox, p proto.EgressPolicy, secret string) *seqSandbox {
		n := &seqSandbox{acked: map[string]bool{}, maybe: map[string]bool{}, secret: secret, policy: p}
		if from != nil {
			n.acked, n.maybe = maps.Clone(from.acked), maps.Clone(from.maybe)
		}
		return n
	}
	// What an operation that makes id may answer.
	refused := func(id string) []string {
		var out []string
		if s.sbx[id] != nil || s.stuck[id] {
			out = append(out, "sandbox already exists")
		}
		if len(s.sbx)+len(s.stuck) >= seqCapacity {
			out = append(out, "node is full")
		}
		return out
	}
	var newPolicy *proto.EgressPolicy // SetEgress under way

	switch b[0] % 16 {
	case 0, 1, 2: // create
		s.tokens++
		tag := fmt.Sprintf("%s-%d", id, s.tokens)
		p := seqPolicy(b[3]>>4, tag)
		no := refused(id)
		err := s.do("create", id, func(ctx context.Context) error {
			_, err := s.n.Create(ctx, proto.NodeCreateRequest{ID: id, Template: "base", Env: map[string]string{"SECRET": tag}, Egress: clonePolicy(&p)})
			return err
		}, no...)
		if err == nil {
			if len(no) > 0 {
				s.fatalf("create %s: want %v", id, no)
			}
			s.sbx[id] = newSandbox(nil, p, tag)
			if !s.hit {
				s.checkTold(id)
			}
		}
	case 3, 4, 5: // write
		s.tokens++
		tok := fmt.Sprintf("t%d-%s", s.tokens, id)
		if m != nil {
			m.maybe[tok] = true
		}
		err := s.do("write "+tok, id, func(ctx context.Context) error {
			return s.guest(ctx, "PUT", id, "/v1/files?path=/"+tok, nil)
		}, notCalled...)
		called(err)
		if err == nil {
			delete(m.maybe, tok)
			m.acked[tok] = true
			delete(survivors, id)
			if !s.hit {
				s.checkTold(id)
			}
		} else {
			delete(survivors, id)
		}
	case 6: // read
		var got map[string]bool
		err := s.do("read", id, func(ctx context.Context) (err error) {
			got, err = s.list(ctx, id)
			return err
		}, notCalled...)
		called(err)
		if err == nil {
			s.checkData(id, got)
			if !s.hit {
				s.checkTold(id)
			}
		}
		delete(survivors, id)
	case 7:
		if err := s.do("pause", id, func(ctx context.Context) error { _, err := s.n.Pause(ctx, id); return err }, notHere...); s.hit {
			s.cut = id
		} else if err == nil {
			m.byUser = true
		}
	case 8:
		if err := s.do("resume", id, func(ctx context.Context) error { _, err := s.n.Resume(ctx, id); return err }, notHere...); s.hit {
			s.cut = id
		} else if err == nil {
			m.byUser = false
		}
		delete(survivors, id)
	case 9, 10:
		s.do("reap", "", func(ctx context.Context) error { s.n.reap(ctx); return nil })
		if !s.hit {
			s.late = map[string]bool{}
			for id := range s.stuck {
				if s.n.sbx[id] != nil {
					s.fatalf("%s had to go and is still there", id)
				}
			}
		}
	case 11: // fork
		no := append(refused(other), notHere...)
		err := s.do("fork "+other+" from", id, func(ctx context.Context) error {
			_, err := s.n.Fork(ctx, id, other)
			return err
		}, no...)
		if err == nil {
			if len(no) > 0 {
				s.fatalf("fork %s: want %v", id, no)
			}
			s.sbx[other] = newSandbox(m, m.policy, m.secret)
			if !s.hit {
				s.checkTold(other)
			}
		}
	case 12: // set the policy
		s.tokens++
		p := seqPolicy(b[3]>>4, fmt.Sprintf("%s-%d", id, s.tokens))
		newPolicy = &p
		err := s.do("set egress of", id, func(context.Context) error { return s.n.SetEgress(id, *clonePolicy(&p)) }, notHere...)
		if err == nil && !s.dead {
			m.policy = p
		}
	case 13:
		s.do("destroy", id, func(ctx context.Context) error { return s.n.Destroy(ctx, id) }, notHere...)
		if e := s.n.sbx[id]; !s.dead && (e == nil || e.state.get() == proto.StateError) {
			delete(s.sbx, id) // for good, also when the runtime still has it
		}
		delete(survivors, id)
	case 14: // a fork through the store, as between two nodes
		no := append(refused(other), notHere...)
		err := s.do("remote fork "+other+" from", id, func(ctx context.Context) error {
			res, err := s.n.SnapshotForFork(ctx, id, other)
			if err != nil {
				return err
			}
			defer s.n.DeleteSnapshotPrefix(context.WithoutCancel(ctx), res.ManifestPrefix) // the gateway's part
			_, err = s.n.RestoreSnapshot(ctx, proto.NodeRestoreRequest{ID: other, ManifestPrefix: res.ManifestPrefix, Template: "base", Env: res.Env, Egress: res.Egress})
			return err
		}, no...)
		if err == nil {
			s.sbx[other] = newSandbox(m, m.policy, m.secret)
			if !s.hit {
				s.checkTold(other)
			}
		}
		delete(survivors, id)
	case 15:
		if b[3]&0x40 == 0 {
			s.logf("crash between two operations")
			s.h.mu.Lock()
			s.die()
			s.h.mu.Unlock()
			break
		}
		s.restart("restart")
		return
	}
	if s.dead {
		s.bury()
		s.disk = s.after
		s.begin(fault{})
		s.start()
		s.reborn(survivors, newPolicy, id)
	}
	s.check()
}

// restart stops the node, with the fault under way, and starts the next one.
func (s *seq) restart(name string) {
	survivors := map[string]bool{}
	for id, e := range s.n.sbx {
		if e.recorded || e.state.get() == proto.StateHibernated {
			survivors[id] = true
		}
	}
	s.do(name, "", func(context.Context) error { return s.n.Close() })
	if s.hit {
		survivors = map[string]bool{} // it may have been unable to save them
	}
	if s.dead {
		s.bury()
		s.disk = s.after
	} else {
		if vms := s.h.liveIDs(); len(vms) > 0 {
			s.fatalf("the node stopped and left VMs: %v", vms)
		}
		if lns := s.h.openListeners(); len(lns) > 0 {
			s.fatalf("the node stopped and left proxies: %v", lns)
		}
	}
	s.begin(fault{})
	s.start()
	s.reborn(survivors, nil, "")
	s.check()
}

// reborn compares a node that just started with the model of the one before.
func (s *seq) reborn(survivors map[string]bool, newPolicy *proto.EgressPolicy, changed string) {
	for id := range survivors {
		if s.n.sbx[id] == nil {
			s.fatalf("%s was hibernated and is gone after the restart", id)
		}
	}
	for id, e := range s.n.sbx {
		m := s.sbx[id]
		if m == nil {
			s.fatalf("%s came back from the dead", id)
		}
		if newPolicy != nil && id == changed && reflect.DeepEqual(e.policy, newPolicy) {
			m.policy = *newPolicy
		}
	}
	maps.DeleteFunc(s.sbx, func(id string, _ *seqSandbox) bool { return s.n.sbx[id] == nil })
	s.dirty = map[string]bool{}
	for _, f := range s.disk.files(s.t.(*testing.T)) {
		id := fileID(f)
		if s.sbx[id] == nil && (s.priv || strings.HasSuffix(f, staleSuffix)) {
			s.fatalf("the new process left %s", f)
		}
		// What a fork left goes with the sandbox, not before.
		if s.sbx[id] == nil || strings.Contains(f, "/fork/") {
			s.dirty[id] = true
		}
	}
}

// fileID is the sandbox of a path from hostDisk.files.
func fileID(f string) string {
	f = strings.TrimPrefix(f, "/")
	kind, rest, _ := strings.Cut(f, "/")
	if kind == recordsDirName {
		return strings.TrimSuffix(strings.TrimSuffix(rest, staleSuffix), recordSuffix)
	}
	id, _, _ := strings.Cut(rest, "/")
	return id
}

// check is what holds between any two operations.
func (s *seq) check() {
	s.t.Helper()
	if len(s.h.wrong) > 0 {
		s.fatalf("the node asked the runtime for: %v", s.h.wrong)
	}
	s.stuck = map[string]bool{}
	want := slices.Collect(maps.Keys(s.sbx))
	for id, e := range s.n.sbx {
		if s.sbx[id] == nil && e.state.get() == proto.StateError {
			s.stuck[id] = true
			want = append(want, id)
		}
	}
	slices.Sort(want)
	if got := *s.n.held(); !slices.Equal(got, want) {
		s.fatalf("the node holds %v, want %v", got, want)
	}
	if c := s.n.Count(); c > seqCapacity {
		s.fatalf("%d sandboxes on a node for %d", c, seqCapacity)
	}
	var vms []string
	for id := range s.stuck {
		if s.h.vm(id) != nil {
			vms = append(vms, id)
		}
	}
	for id, m := range s.sbx {
		e := s.n.sbx[id]
		if !e.op.TryLock() {
			s.fatalf("%s is still locked", id)
		}
		e.op.Unlock()
		if !reflect.DeepEqual(e.policy, &m.policy) || !reflect.DeepEqual(e.proxy.Policy(), m.policy) {
			s.fatalf("%s has the policy %+v, its proxy %+v, want %+v", id, e.policy, e.proxy.Policy(), m.policy)
		}
		if got := e.spec.Env["SECRET"]; got != m.secret {
			s.fatalf("%s has the environment of another sandbox: %q, want %q", id, got, m.secret)
		}
		if byUser := e.pausedBy == proto.PausedByUser; s.cut == id {
			m.byUser = byUser // either is right
		} else if byUser != m.byUser {
			s.fatalf("%s is paused by %q, a client paused it: %v", id, e.pausedBy, m.byUser)
		}
		// Between a fork that could not pause it again and the next reap.
		late := s.hit && e.pausedBy == proto.PausedByUser || s.late[id]
		s.late[id] = late && e.state.get() == proto.StateRunning
		if state := e.state.get(); state == proto.StateRunning && e.pausedBy != "" && !late || e.pauseReason() != e.pausedBy {
			s.fatalf("%s is %s, paused by %q, shown %q", id, state, e.pausedBy, e.pauseReason())
		}
		_, err := os.Stat(s.disk.record(id))
		if hasRecord := err == nil; hasRecord != e.recorded {
			s.fatalf("%s: record on disk: %v, the node thinks %v", id, hasRecord, e.recorded)
		}
		vm := s.h.vm(id)
		state := e.state.get()
		switch state {
		case proto.StateRunning, proto.StatePaused:
			if vm == nil && state == proto.StatePaused && e.manifest != nil {
				continue // the last step of its hibernation failed after its effect
			}
			vms = append(vms, id)
			if vm == nil {
				s.fatalf("%s is %s without a VM", id, state)
			}
			vm.mu.Lock()
			paused := vm.paused != nil
			vm.mu.Unlock()
			if paused != (state == proto.StatePaused) {
				s.fatalf("%s is %s, its VM paused: %v", id, state, paused)
			}
			if state == proto.StateRunning && (e.recorded || e.manifest != nil) {
				s.fatalf("%s runs and could be resumed from an old snapshot", id)
			}
		case proto.StateHibernated:
			if vm != nil && e.leftover {
				vms = append(vms, id)
			}
			if err := s.n.snapshotExists(context.Background(), id, e.manifest); err != nil && !errors.Is(err, errInjected) {
				s.fatalf("%s is hibernated without a snapshot: %v", id, err)
			}
		default:
			s.fatalf("%s is %q", id, state)
		}
	}
	slices.Sort(vms)
	if got := s.h.liveIDs(); !slices.Equal(got, vms) {
		s.fatalf("VMs %v, want %v", got, vms)
	}
	for _, id := range s.h.openListeners() {
		if s.sbx[id] == nil {
			s.fatalf("the proxy of %s still listens", id)
		}
	}
	for _, f := range s.disk.files(s.t.(*testing.T)) {
		if id := fileID(f); !s.dirty[id] && !s.stuck[id] && (s.sbx[id] == nil || strings.Contains(f, "/fork/")) {
			s.fatalf("%s was left on disk", f)
		}
	}
}

func randomOps(seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, 0))
	b := make([]byte, 1+seqOpLen*(5+r.IntN(60)))
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

func TestSequences(t *testing.T) {
	run := func(seed uint64) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) { runSequence(t, t.TempDir(), randomOps(seed)) })
	}
	if *seqSeed != 0 {
		run(*seqSeed)
		return
	}
	if *seqTime == 0 {
		for seed := uint64(1); seed <= 15; seed++ {
			run(seed)
		}
		return
	}
	n := 0
	for end := time.Now().Add(*seqTime); time.Now().Before(end) && !t.Failed(); n++ {
		run(rand.Uint64() | 1)
	}
	t.Logf("%d sequences", n)
}

func FuzzSequence(f *testing.F) {
	for seed := uint64(100); seed < 103; seed++ {
		f.Add(randomOps(seed)[:1+seqOpLen*8])
	}
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 1+seqOpLen*40 {
			return
		}
		runSequence(t, t.TempDir(), ops)
	})
}

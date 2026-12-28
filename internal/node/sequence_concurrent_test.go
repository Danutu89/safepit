package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// TestConcurrentSequences runs the operations of sequence_test.go from several
// callers at once, on the same few sandboxes, under a reaper that never rests
// and a gateway that keeps asking what the node holds. Half of the runs have
// failures, half of all end in a crash. The seed gives the operations of each
// caller and the failures; the interleaving is the scheduler's, so a seed may
// need a few tries.
//
//	go test -race ./internal/node -run TestConcurrentSequences -seq.time 20m
//	go test -race ./internal/node -run TestConcurrentSequences -seq.seed 123 -count 50
func TestConcurrentSequences(t *testing.T) {
	run := func(seed uint64) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) { runConcurrent(t, seed) })
	}
	if *seqSeed != 0 {
		run(*seqSeed)
		return
	}
	if *seqTime == 0 {
		for seed := uint64(1); seed <= 8; seed++ {
			run(seed)
		}
		return
	}
	n := 0
	for end := time.Now().Add(*seqTime); time.Now().Before(end) && !t.Failed(); n++ {
		run(rand.Uint64() | 1)
	}
	t.Logf("%d runs", n)
}

const (
	conCallers  = 5
	conOps      = 40
	conCapacity = 4
	conKept     = "sb-kept" // nobody destroys this one
)

var conIDs = []string{"sb-a", "sb-b", "sb-c", "sb-d", conKept}

type conRun struct {
	t      *testing.T
	disk   hostDisk
	h      *seqHost
	n      *Node
	rate   float64       // how often a step goes wrong
	frozen chan struct{} // not nil: the process is dead, and stands still until it is closed
	tokens atomic.Int64

	// writing counts the requests that each guest serves: the idle timeout is
	// so short here that one may still be on its way when it has passed.
	// A request may never be answered when another caller pauses the sandbox
	// meanwhile: pausing and paused count the beginnings and ends of Pause.
	writing, pausing, paused map[string]*atomic.Int64

	mu    sync.Mutex // of rnd, frozen, dirty and trace
	rnd   *rand.Rand
	dirty bool // the store refused to delete something
	trace []string
}

func (c *conRun) logf(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.trace = append(c.trace, fmt.Sprintf(format, args...))
}

func (c *conRun) errorf(format string, args ...any) {
	c.t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.t.Failed() {
		c.t.Errorf("%s\nafter:\n%s", fmt.Sprintf(format, args...), strings.Join(c.trace[max(0, len(c.trace)-300):], "\n"))
	}
}

// conCaller is the context key of what ends an operation's context.
type conCaller struct{}

func (c *conRun) at(ctx context.Context, step, id string) (after bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if frozen := c.frozen; frozen != nil {
		c.mu.Unlock()
		<-frozen
		c.mu.Lock()
		return false, errDead
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if c.rnd.IntN(4) == 0 { // let the others in
		d := time.Duration(c.rnd.IntN(100)) * time.Microsecond
		c.mu.Unlock()
		time.Sleep(d)
		c.mu.Lock()
	}
	if c.rate == 0 || c.rnd.Float64() >= c.rate {
		return false, nil
	}
	kind := []faultKind{failBefore, failAfter, callerGone}[c.rnd.IntN(3)]
	c.trace = append(c.trace, fmt.Sprintf("      %s %s %s", step, id, faultNames[kind]))
	if leave, ok := ctx.Value(conCaller{}).(context.CancelFunc); ok && kind == callerGone {
		leave()
		return false, ctx.Err()
	}
	if step == "delete" || step == "list" || step == "removetree" {
		c.dirty = true
	}
	return kind == failAfter, errInjected
}

func (c *conRun) atRecord(string) {
	c.mu.Lock()
	frozen := c.frozen
	c.mu.Unlock()
	if frozen != nil {
		<-frozen
	}
}

func (c *conRun) start() {
	h := newSeqHost()
	if c.h != nil {
		h.ledger = c.h.ledger
	}
	h.at = c.at
	h.inFlight = func(id string) int {
		if n := c.writing[id]; n != nil {
			return int(n.Load())
		}
		return 0
	}
	c.h = h
	for _, d := range []string{c.disk.state, c.disk.snaps} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			c.t.Fatal(err)
		}
	}
	disk, err := snapshot.NewDisk(c.disk.snaps)
	if err != nil {
		c.t.Fatal(err)
	}
	c.n = New(Config{
		ID: "n1", Runtime: seqRuntime{h}, Snapshots: seqStore{disk, h}, Capacity: conCapacity,
		IdleTimeout: 200 * time.Microsecond, HibernateAfter: 200 * time.Microsecond,
		StateDir: c.disk.state, SnapshotsPrivate: true,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	c.n.records.atStep = c.atRecord
	c.n.retellAfter = 0
	c.n.openGrace = 5 * time.Millisecond // nobody may resume what a call waits for
}

// files asks a sandbox for its files.
func (c *conRun) files(id string) (map[string]bool, error) {
	w := httptest.NewRecorder()
	c.n.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/internal/v1/sandboxes/"+id+"/guest/v1/files/list?path=/", nil))
	var list []proto.FileEntry
	if w.Code != http.StatusOK {
		return nil, fmt.Errorf("status %d: %s", w.Code, w.Body)
	}
	err := json.Unmarshal(w.Body.Bytes(), &list)
	got := map[string]bool{}
	for _, f := range list {
		got[f.Name] = true
	}
	return got, err
}

// caller runs the operations of one caller.
func (c *conRun) caller(who int, rnd *rand.Rand, stop <-chan struct{}) {
	n := c.n
	for i := 0; i < conOps; i++ {
		select {
		case <-stop:
			return
		default:
		}
		id, other := conIDs[rnd.IntN(len(conIDs))], conIDs[rnd.IntN(len(conIDs)-1)]
		tok := fmt.Sprintf("t%d-%s", c.tokens.Add(1), id)
		p := seqPolicy(byte(rnd.IntN(2)), tok)
		ctx, cancel := context.WithCancel(context.Background())
		ctx = context.WithValue(ctx, conCaller{}, cancel)
		var name string
		var err error
		allowed := []string{runtime.ErrNotFound.Error(), "404"}
		op := rnd.IntN(16)
		if id == conKept {
			allowed = nil
			if op == 0 || op == 1 || op == 13 {
				op = 4 // neither created again nor destroyed
			}
		}
		switch op {
		case 0, 1:
			name, allowed = "create "+id, []string{"already exists", "node is full"}
			_, err = n.Create(ctx, proto.NodeCreateRequest{ID: id, Template: "base", Env: map[string]string{"SECRET": tok}, Egress: &p})
		case 2, 3, 4, 5, 6:
			name = "write " + tok
			w := httptest.NewRecorder()
			pausesBefore := c.paused[id].Load()
			c.writing[id].Add(1)
			n.Handler().ServeHTTP(w, httptest.NewRequestWithContext(ctx, "PUT", "/internal/v1/sandboxes/"+id+"/guest/v1/files?path=/"+tok, strings.NewReader("x")))
			c.writing[id].Add(-1)
			if w.Code != http.StatusOK {
				err = fmt.Errorf("status %d: %s", w.Code, w.Body)
				if c.pausing[id].Load() > 0 {
					allowed = append(allowed, proto.CodeSandboxPaused)
				}
				if id != conKept || c.pausing[id].Load() > pausesBefore {
					// Destroyed, or paused and then hibernated, while it answered.
					allowed = append(allowed, "502")
				}
			}
		case 7, 8:
			name = "pause " + id
			c.pausing[id].Add(1)
			_, err = n.Pause(ctx, id)
			c.paused[id].Add(1)
		case 9:
			name = "resume " + id
			_, err = n.Resume(ctx, id)
		case 10, 11:
			name = "fork " + id + " to " + other
			allowed = append(allowed, "already exists", "node is full")
			_, err = n.Fork(ctx, id, other)
		case 12:
			name = "set egress of " + id
			err = n.SetEgress(id, p)
		case 13:
			name = "destroy " + id
			err = n.Destroy(ctx, id)
		case 14, 15:
			// The gateway never gives two forks the same id.
			other = fmt.Sprintf("sb-r%d", c.tokens.Add(1))
			name = "remote fork " + id + " to " + other
			allowed = append(allowed, "node is full")
			var res *proto.NodeSnapshotResponse
			if res, err = n.SnapshotForFork(ctx, id, other); err == nil {
				_, err = n.RestoreSnapshot(ctx, proto.NodeRestoreRequest{ID: other, ManifestPrefix: res.ManifestPrefix, Template: "base", Env: res.Env, Egress: res.Egress})
				n.DeleteSnapshotPrefix(context.WithoutCancel(ctx), res.ManifestPrefix)
			}
			if err == nil {
				if err = n.Destroy(ctx, other); err != nil {
					name = "destroy " + other
				}
			}
		}
		cancel()
		c.logf("%d: %s = %v", who, name, err)
		c.mu.Lock()
		dead := c.frozen != nil
		c.mu.Unlock()
		if err != nil && c.rate == 0 && !dead && !slices.ContainsFunc(allowed, func(a string) bool { return strings.Contains(err.Error(), a) }) {
			c.errorf("%s failed although nothing went wrong: %v", name, err)
		}
	}
}

func goIn(wg *sync.WaitGroup, f func()) {
	wg.Add(1)
	go func() { defer wg.Done(); f() }()
}

func runConcurrent(t *testing.T, seed uint64) {
	before := goruntime.NumGoroutine()
	rnd := rand.New(rand.NewPCG(seed, 1))
	dir := t.TempDir()
	c := &conRun{t: t, disk: hostDisk{filepath.Join(dir, "1", "state"), filepath.Join(dir, "1", "snaps")}, rnd: rand.New(rand.NewPCG(seed, 2)),
		writing: map[string]*atomic.Int64{}, pausing: map[string]*atomic.Int64{}, paused: map[string]*atomic.Int64{}}
	for _, id := range conIDs {
		c.writing[id], c.pausing[id], c.paused[id] = new(atomic.Int64), new(atomic.Int64), new(atomic.Int64)
	}
	c.start()
	if _, err := c.n.Create(context.Background(), proto.NodeCreateRequest{ID: conKept, Template: "base", Env: map[string]string{"SECRET": conKept}}); err != nil {
		t.Fatal(err)
	}
	if rnd.IntN(2) == 0 {
		c.mu.Lock()
		c.rate = []float64{0.01, 0.05, 0.2}[rnd.IntN(3)]
		c.mu.Unlock()
	}
	crashes := rnd.IntN(2) == 0
	crashAfter := time.Duration(rnd.IntN(30)) * time.Millisecond

	stop, calm := make(chan struct{}), make(chan struct{})
	var callers, others sync.WaitGroup
	n := c.n
	for i := range conCallers {
		r := rand.New(rand.NewPCG(seed, uint64(10+i)))
		goIn(&callers, func() { c.caller(i, r, stop) })
	}
	goIn(&others, func() { // the reaper
		for {
			select {
			case <-calm:
				return
			default:
				n.reap(context.Background())
				time.Sleep(100 * time.Microsecond)
			}
		}
	})
	goIn(&others, func() { // the gateway
		for {
			select {
			case <-calm:
				return
			default:
			}
			if held := *n.held(); !slices.Contains(held, conKept) {
				c.errorf("the node says that it holds %v, without %s", held, conKept)
			}
			if _, err := n.Get(conKept); err != nil {
				c.errorf("get %s: %v", conKept, err)
			}
			if got := n.Count(); got > conCapacity {
				c.errorf("%d sandboxes on a node for %d", got, conCapacity)
			}
			time.Sleep(50 * time.Microsecond)
		}
	})
	if crashes {
		time.Sleep(crashAfter)
		c.crash(filepath.Join(dir, "2"), func() {
			close(stop)
			close(calm)
			c.wait("the callers of a dead node", callers.Wait)
			c.wait("the reaper of a dead node", others.Wait)
		})
	} else {
		c.wait("the callers", callers.Wait)
		close(calm)
		c.wait("the reaper", others.Wait)
		c.mu.Lock()
		c.rate = 0
		c.mu.Unlock()
		c.quiet(false)
		// The next process takes over what was hibernated, no more and no less.
		held := []string{}
		for _, id := range *c.n.held() {
			if c.n.sbx[id].recorded {
				held = append(held, id)
			}
		}
		c.wait("the stop", func() {
			if err := c.n.Close(); err != nil {
				c.errorf("close: %v", err)
			}
		})
		if vms, lns := c.h.liveIDs(), c.h.openListeners(); len(vms)+len(lns) > 0 {
			c.errorf("the node stopped and left the VMs %v and the proxies %v", vms, lns)
		}
		c.violations()
		c.start()
		if now := *c.n.held(); !slices.Equal(now, held) {
			c.errorf("the node had %v hibernated, after a restart it holds %v", held, now)
		}
	}
	c.quiet(true)
	for _, id := range *c.n.held() {
		if err := c.n.Destroy(context.Background(), id); err != nil {
			c.errorf("destroy %s: %v", id, err)
		}
	}
	if vms, lns := c.h.liveIDs(), c.h.openListeners(); len(vms)+len(lns) > 0 {
		c.errorf("everything is destroyed but the VMs %v and the proxies %v", vms, lns)
	}
	if files := c.disk.files(t); len(files) > 0 && !c.dirty {
		c.errorf("everything is destroyed but %v", files)
	}
	c.wait("the last stop", func() { c.n.Close() })
	c.violations()

	for end := time.Now().Add(5 * time.Second); goruntime.NumGoroutine() > before; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			buf := make([]byte, 1<<20)
			t.Fatalf("%d goroutines before, %d after\n%s", before, goruntime.NumGoroutine(), buf[:goruntime.Stack(buf, true)])
		}
	}
}

func (c *conRun) wait(what string, f func()) {
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		buf := make([]byte, 1<<20)
		c.t.Fatalf("%s hangs\n%s", what, buf[:goruntime.Stack(buf, true)])
	}
}

func (c *conRun) violations() {
	c.h.mu.Lock()
	wrong := c.h.wrong
	c.h.mu.Unlock()
	if len(wrong) > 0 {
		c.errorf("the node asked the runtime for: %v", wrong)
	}
}

// crash stops the process where it is, and starts another on what was on the
// disk then. end waits for the callers of the dead one.
func (c *conRun) crash(base string, end func()) {
	frozen := make(chan struct{})
	c.mu.Lock()
	c.frozen = frozen
	c.mu.Unlock()
	// What was past its last step still reaches the disk; then all is still.
	next := hostDisk{filepath.Join(base, "state"), filepath.Join(base, "snaps")}
	last, still := "", 0
	for still < 5 {
		time.Sleep(2 * time.Millisecond)
		now := diskState(c.disk)
		if now == last {
			still++
		} else {
			last, still = now, 0
		}
	}
	for from, to := range map[string]string{c.disk.state: next.state, c.disk.snaps: next.snaps} {
		if err := os.CopyFS(to, os.DirFS(from)); err != nil {
			c.t.Fatal(err)
		}
	}
	old, h := c.n, c.h
	close(frozen)
	seqRuntime{h}.Close() // or a request to a paused VM waits for a resume that never comes
	end()
	c.wait("closing a dead node", func() { old.Close() })
	seqRuntime{h}.Close()
	c.violations()

	c.mu.Lock()
	c.rate, c.frozen, c.disk, c.dirty = 0, nil, next, false
	c.trace = append(c.trace, "crash")
	c.mu.Unlock()
	var recorded []string
	for _, f := range next.files(c.t) {
		if strings.HasSuffix(f, recordSuffix) {
			recorded = append(recorded, fileID(f))
		}
	}
	slices.Sort(recorded)
	c.start()
	if held := *c.n.held(); !slices.Equal(held, recorded) {
		c.errorf("the new process holds %v, on disk there were records of %v", held, recorded)
	}
}

func diskState(d hostDisk) string {
	var b strings.Builder
	for _, root := range []string{d.state, d.snaps} {
		filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
			if err == nil {
				if fi, err := e.Info(); err == nil {
					fmt.Fprintln(&b, p, fi.Size(), fi.ModTime().UnixNano())
				}
			}
			return nil
		})
	}
	return b.String()
}

// quiet checks a node at rest: nobody calls and nothing fails.
func (c *conRun) quiet(ask bool) {
	c.t.Helper()
	c.violations()
	c.n.reap(context.Background()) // what is stuck goes now
	var vms []string
	held := *c.n.held()
	for _, id := range held {
		e := c.n.sbx[id]
		if !e.op.TryLock() {
			c.errorf("%s is still locked", id)
			return
		}
		e.op.Unlock()
		state, vm := e.state.get(), c.h.vm(id)
		switch state {
		case proto.StateRunning, proto.StatePaused:
			if vm == nil && !(state == proto.StatePaused && e.manifest != nil) {
				c.errorf("%s is %s without a VM", id, state)
			}
			if vm != nil {
				vms = append(vms, id)
				vm.mu.Lock()
				paused := vm.paused != nil
				vm.mu.Unlock()
				if paused != (state == proto.StatePaused) {
					c.errorf("%s is %s, its VM paused: %v", id, state, paused)
				}
			}
		case proto.StateHibernated:
			if err := c.n.snapshotExists(context.Background(), id, e.manifest); err != nil {
				c.errorf("%s is hibernated without a snapshot: %v", id, err)
			}
		default:
			c.errorf("%s is %q", id, state)
		}
		if _, err := os.Stat(c.disk.record(id)); (err == nil) != e.recorded || err != nil && !errors.Is(err, os.ErrNotExist) {
			c.errorf("%s: record on disk: %v, the node thinks %v", id, err, e.recorded)
		}
	}
	if got := c.h.liveIDs(); !slices.Equal(got, vms) {
		c.errorf("VMs %v, want %v", got, vms)
	}
	for _, id := range c.h.openListeners() {
		if !slices.Contains(held, id) {
			c.errorf("the proxy of %s still listens", id)
		}
	}
	if !ask {
		return
	}
	for _, id := range held {
		if c.n.sbx[id].pausedBy == proto.PausedByUser {
			if _, err := c.files(id); err == nil || !strings.Contains(err.Error(), proto.CodeSandboxPaused) {
				c.errorf("%s, which a client paused, answers: %v", id, err)
			}
			if _, err := c.n.Resume(context.Background(), id); err != nil {
				c.errorf("resume %s: %v", id, err)
				continue
			}
		}
		got, err := c.files(id)
		if err != nil {
			c.errorf("%s does not answer: %v", id, err)
			continue
		}
		e, vm := c.n.sbx[id], c.h.vm(id)
		if err := c.h.ledger.has(vm.n, got); err != nil {
			c.errorf("%s: %v", id, err)
		}
		vm.mu.Lock()
		if want := guestEnvFor(e); !maps.Equal(vm.env, want) {
			c.errorf("the guest of %s has the environment %v, want %v", id, vm.env, want)
		}
		if pol := e.proxy.Policy(); e.policy != nil && pol.Intercepts() && vm.ca != string(e.proxy.CACertPEM()) {
			c.errorf("the guest of %s does not trust its proxy's CA", id)
		}
		vm.mu.Unlock()
	}
	c.violations()
}

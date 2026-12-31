package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func (r *keptRuntime) MoveHost(context.Context, string, runtime.Spec) (runtime.MoveHost, error) {
	return r.host, nil
}

func (r *keptRuntime) FitsMove(has, from runtime.MoveHost) string {
	if has != from {
		return "another version"
	}
	return ""
}

func (r *keptRuntime) CPUTemplateName() string { return r.cpu }

const moveID = "mv_1"

var moveKey = []byte("0123456789abcdef0123456789abcdef")

// movePair is two nodes on one snapshot store.
type movePair struct{ a, b keptNode }

func newMovePair(t *testing.T) movePair {
	t.Helper()
	snaps := t.TempDir()
	return movePair{
		startMover(t, "n1", hostDisk{t.TempDir(), snaps}, newKeptMachine(t)),
		startMover(t, "n2", hostDisk{t.TempDir(), snaps}, newKeptMachine(t)),
	}
}

// startMover is startKept for a node of a pair: a snapshot also has the guest's
// file "note".
func startMover(t *testing.T, id string, d hostDisk, m *keptMachine, change ...func(*Config, *keptRuntime)) keptNode {
	t.Helper()
	rt := &keptRuntime{hookRuntime: &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}, m: m}
	keepNotes(rt, d.snaps)
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		t.Fatal(err)
	}
	log := &bytes.Buffer{}
	cfg := Config{ID: id, Runtime: rt, Snapshots: disk, StateDir: d.state, EgressHostAccess: true,
		HibernateAfter: time.Hour, Logger: slog.New(slog.NewTextHandler(&lockedWriter{w: log}, nil))}
	for _, c := range change {
		c(&cfg, rt)
	}
	n := New(cfg)
	n.moveGrace = 200 * time.Millisecond
	k := keptNode{n, rt, log, d}
	t.Cleanup(func() {
		if !rt.gone() && !n.moved() {
			k.Close()
		}
	})
	return k
}

func keepNotes(rt *keptRuntime, snaps string) {
	at := func(id string) string { return filepath.Join(snaps, "sandboxes", id, "hibernate", "note") }
	rt.onSnapshot = func(_ context.Context, id, prefix string) error {
		if rt.dead() {
			return errors.New("its node was killed")
		}
		b, err := os.ReadFile(filepath.Join(rt.root(id), "note"))
		if err == nil {
			err = os.WriteFile(at(id), b, 0o600)
		}
		return err
	}
	rt.afterRestore = func(id string) {
		if b, err := os.ReadFile(at(id)); err == nil {
			_ = os.WriteFile(filepath.Join(rt.root(id), "note"), b, 0o600)
		}
	}
}

// restart is a kill -9 of the node and its next start.
func (k keptNode) restart(t *testing.T) keptNode {
	t.Helper()
	return k.startAgain(t, k.killed(t))
}

// killed is the directory of a node that was killed at this moment.
func (k keptNode) killed(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(k.disk.state)); err != nil {
		t.Error(err)
	}
	k.rt.stateMu.Lock()
	k.rt.killed = true
	k.rt.stateMu.Unlock()
	return dir
}

func (k keptNode) startAgain(t *testing.T, state string) keptNode {
	t.Helper()
	return startMover(t, k.ID(), hostDisk{state, k.disk.snaps}, k.rt.m)
}

// step makes a call of a move.
func moveStep[A any](t *testing.T, n keptNode, id, step string, req any) (a A, code int, body string) {
	t.Helper()
	code, body = callNode(t, n.Handler(), "POST", "/internal/v1/sandboxes/"+id+"/move/"+step, req)
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &a); err != nil {
			t.Fatal(err)
		}
	}
	return a, code, body
}

func mustStep[A any](t *testing.T, n keptNode, id, step string, req any) A {
	t.Helper()
	a, code, body := moveStep[A](t, n, id, step, req)
	if code != http.StatusOK {
		t.Fatalf("%s on %s: %d %s\n%s", step, n.ID(), code, body, n.log)
	}
	return a
}

func (p movePair) offer(t *testing.T, id string) proto.MoveOffer {
	t.Helper()
	o := mustStep[proto.MoveOffer](t, p.a, id, "ask", proto.MoveAsk{MoveID: moveID})
	mustStep[struct{}](t, p.b, id, "reserve", proto.MoveReserve{MoveID: moveID, Needs: o.Needs})
	return o
}

func (p movePair) out(t *testing.T, id string) proto.MoveBundle {
	t.Helper()
	return mustStep[proto.MoveBundle](t, p.a, id, "out", proto.MoveOut{MoveID: moveID, To: p.b.ID(), Key: moveKey})
}

func arrival(b proto.MoveBundle) proto.MoveIn {
	return proto.MoveIn{MoveID: moveID, Key: moveKey, State: b.State, Sealed: b.Sealed}
}

func settle(t *testing.T, n keptNode, id string, yours bool) proto.MoveSettled {
	t.Helper()
	return mustStep[proto.MoveSettled](t, n, id, "settle", proto.MoveSettle{MoveID: moveID, Yours: yours})
}

// move does it all.
func (p movePair) move(t *testing.T, id string) proto.MoveSettled {
	t.Helper()
	p.offer(t, id)
	mustStep[struct{}](t, p.b, id, "in", arrival(p.out(t, id)))
	s := settle(t, p.b, id, true)
	if s := settle(t, p.a, id, false); s.State != "" {
		t.Errorf("the node that it left still has it: %+v", s)
	}
	return s
}

// execOn runs a command in a sandbox as the gateway does.
func execOn(t *testing.T, n keptNode, id, shell string) (code int, out string) {
	t.Helper()
	code, body := callNode(t, n.Handler(), "POST", "/internal/v1/sandboxes/"+id+"/guest/v1/exec", proto.ExecRequest{Shell: shell})
	if code != http.StatusOK {
		return code, body
	}
	var r proto.ExecResult
	if err := json.Unmarshal([]byte(body), &r); err != nil || r.ExitCode != 0 {
		t.Fatalf("%s: %+v %v", shell, r, err)
	}
	return code, r.Stdout
}

func createNoted(t *testing.T, n keptNode, id string) {
	t.Helper()
	pol := testPolicy
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: id, Env: map[string]string{"SECRET": testEnvSecret}, Egress: &pol, MemoryMiB: 256}); err != nil {
		t.Fatal(err)
	}
	if code, out := execOn(t, n, id, "echo kept > $HOME/note"); code != http.StatusOK {
		t.Fatal(code, out)
	}
}

// usableOn checks that exactly one of the nodes has the sandbox, with its file.
func usableOn(t *testing.T, id string, has, hasNot keptNode) {
	t.Helper()
	if code, out := execOn(t, has, id, "cat $HOME/note"); code != http.StatusOK || out != "kept\n" {
		t.Errorf("the sandbox on %s: %d %q\n%s", has.ID(), code, out, has.log)
	}
	if code, out := execOn(t, hasNot, id, "cat $HOME/note"); code == http.StatusOK {
		t.Errorf("%s has the sandbox too: %q", hasNot.ID(), out)
	}
	if alive := hasNot.rt.m.alive(); len(alive) != 0 {
		t.Errorf("%s still runs %v", hasNot.ID(), alive)
	}
	if held := heldIDs(t, hasNot.Node); len(held) != 0 {
		t.Errorf("%s still holds %v", hasNot.ID(), held)
	}
	for _, n := range []keptNode{has, hasNot} {
		if m := n.moves.list(); len(m) != 0 {
			t.Errorf("%s is still in moves: %v", n.ID(), m)
		}
	}
	_ = filepath.WalkDir(hasNot.disk.state, func(p string, _ os.DirEntry, err error) error {
		if err != nil || strings.Contains(filepath.Base(p), id) {
			t.Errorf("%s still has %s (%v)", hasNot.ID(), p, err)
		}
		return nil
	})
}

func TestSandboxMovesToAnotherNode(t *testing.T) {
	for _, state := range []string{proto.StateRunning, proto.StatePaused, proto.StateHibernated} {
		t.Run(state, func(t *testing.T) {
			p := newMovePair(t)
			createNoted(t, p.a, "sb1")
			if _, err := p.a.PutLease(t.Context(), "sb1", "agent", 3600); err != nil {
				t.Fatal(err)
			}
			e := p.a.entry(t, "sb1")
			e.egressIn, e.egressOut = 111, 222
			e.proxy.SetBlocked([]proto.BlockedHost{{Host: "blocked.example", Port: 443, LastAt: time.Now()}})
			e.idle = proto.IdleLimits{IdlePauseSec: 1234}
			e.run.began = time.Unix(1700000000, 0).UTC()
			e.run.shown.Store(&proto.SandboxRun{State: proto.RunRunning, PID: 42})
			leases := maps.Clone(e.leases.until)
			ca := string(e.proxy.CACertPEM())
			want := state
			if state != proto.StateRunning {
				if _, err := p.a.Pause(t.Context(), "sb1"); err != nil {
					t.Fatal(err)
				}
			}
			if state == proto.StateHibernated {
				e.pausedAt = time.Now().Add(-2 * time.Hour)
				p.a.reap(t.Context())
			}
			if state == proto.StatePaused {
				want = proto.StateHibernated
			}
			history, err := p.a.ExecHistory("sb1")
			if err != nil || len(history) != 1 {
				t.Fatal(history, err)
			}
			last, events, sent := e.idleSince(), len(p.a.events.waiting), p.a.view(e).EgressBytesOut

			offer := p.offer(t, "sb1")
			if offer.State != state || len(offer.Open) != 0 {
				t.Errorf("offer: %+v", offer)
			}
			if s := p.move(t, "sb1"); s.State != want || s.Error != "" {
				t.Fatalf("settled: %+v, want it %s\n%s", s, want, p.b.log)
			}

			g := p.b.entry(t, "sb1")
			if g.spec.Env["SECRET"] != testEnvSecret || g.policy.Credentials[0].Value != testCredSecret || !g.policy.InterceptTLS || g.policy.BlockPrivate == nil {
				t.Error("its environment or its policy is another one")
			}
			if string(g.proxy.CACertPEM()) != ca {
				t.Error("its proxy has another CA")
			}
			if !maps.EqualFunc(g.leases.until, leases, time.Time.Equal) {
				t.Errorf("leases: %v, want %v", g.leases.until, leases)
			}
			if v := p.b.view(g); v.EgressBytesIn != 111 || v.EgressBytesOut != sent || sent <= 222 || g.idle.IdlePauseSec != 1234 {
				t.Errorf("counters and limits: %+v %+v", v, g.idle)
			}
			if !g.idleSince().Equal(last) {
				t.Errorf("last active %v, want %v", g.idleSince(), last)
			}
			if r := g.run.shown.Load(); r == nil || r.PID != 42 || !g.run.began.Equal(e.run.began) {
				t.Errorf("run: %+v", r)
			}
			if b := g.proxy.Blocked(0); len(b) != 1 || b[0].Host != "blocked.example" {
				t.Errorf("blocked: %v", b)
			}
			if h, err := p.b.ExecHistory("sb1"); err != nil || len(h) != 1 || h[0].ID != history[0].ID || h[0].State != history[0].State {
				t.Errorf("history: %+v %v, want %+v", h, err, history)
			}
			if state != proto.StateRunning && g.pausedBy != proto.PausedByUser {
				t.Errorf("paused by %q", g.pausedBy)
			}
			if a, b := len(p.a.events.waiting), len(p.b.events.waiting); a != events || b != 0 {
				t.Errorf("the move made events: %d here and %d there", a-events, b)
			}
			// A request that comes too late learns where to go.
			if code, _ := execOn(t, p.a, "sb1", "true"); code != http.StatusServiceUnavailable {
				t.Errorf("on the node that it left: %d", code)
			}
			if state != proto.StateRunning {
				if _, err := p.b.Resume(t.Context(), "sb1"); err != nil {
					t.Fatal(err)
				}
			}
			usableOn(t, "sb1", p.b, p.a)

			// A new start of A leaves the snapshots of B alone, and B goes on
			// with them.
			g.pausedAt = time.Time{}
			if _, err := p.b.Pause(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			g.pausedAt = time.Now().Add(-2 * time.Hour)
			p.b.reap(t.Context())
			p.a = p.a.restart(t)
			p.b = p.b.restart(t)
			if _, err := p.b.Resume(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			usableOn(t, "sb1", p.b, p.a)
			if err := p.b.Destroy(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if left := blobs(t, p.b.Node, "sandboxes/sb1/"); len(left) != 0 {
				t.Errorf("left in the store: %v", left)
			}
		})
	}
}

// A node is killed between any two steps of a call, and the gateway settles as
// its store says: nobody has the sandbox twice, and it is never lost.
func TestCutMoveLeavesOneSandbox(t *testing.T) {
	// settled ends the move as the gateway would.
	settled := func(t *testing.T, p movePair, onB bool) {
		t.Helper()
		has, hasNot := p.a, p.b
		if onB {
			has, hasNot = p.b, p.a
		}
		// It may have to say so again after a restart.
		for range 2 {
			settle(t, hasNot, "sb1", false)
			settle(t, has, "sb1", true)
		}
		usableOn(t, "sb1", has, hasNot)
		hasNot = hasNot.restart(t)
		has = has.restart(t)
		usableOn(t, "sb1", has, hasNot)
	}
	// cut kills n when it gets to a step, runs f, and starts it again.
	cut := func(t *testing.T, n *keptNode, step string, f func()) {
		t.Helper()
		var dir string
		n.records.atStep = func(s string) {
			if s == step && dir == "" {
				dir = n.killed(t)
			}
		}
		f()
		if dir == "" {
			t.Fatalf("it never got to %q", step)
		}
		*n = n.startAgain(t, dir)
	}
	outSteps := []string{"marked", "snapshot on disk", "record not written", "record in a temporary file", "record written, mark still there", "move marked"}
	inSteps := []string{"arrival marked", "record not written", "record in a temporary file", "record written, mark still there", "arrived"}

	for _, step := range outSteps {
		t.Run("A in out: "+step, func(t *testing.T) {
			p := newMovePair(t)
			createNoted(t, p.a, "sb1")
			p.offer(t, "sb1")
			cut(t, &p.a, step, func() {
				moveStep[proto.MoveBundle](t, p.a, "sb1", "out", proto.MoveOut{MoveID: moveID, To: "n2", Key: moveKey})
			})
			settled(t, p, false)
		})
	}
	t.Run("A in out, which is asked again", func(t *testing.T) {
		p := newMovePair(t)
		createNoted(t, p.a, "sb1")
		p.offer(t, "sb1")
		ca := string(p.a.entry(t, "sb1").proxy.CACertPEM())
		cut(t, &p.a, "move marked", func() { p.out(t, "sb1") })
		mustStep[struct{}](t, p.b, "sb1", "in", arrival(p.out(t, "sb1")))
		settled(t, p, true)
		if string(p.b.entry(t, "sb1").proxy.CACertPEM()) != ca {
			t.Error("the CA of the sandbox got lost on the way")
		}
	})
	for _, step := range inSteps {
		for _, onB := range []bool{false, true} {
			if onB && step != "arrived" {
				continue // the gateway switches only after an answer
			}
			t.Run(fmt.Sprintf("B in in: %s, then on B: %v", step, onB), func(t *testing.T) {
				p := newMovePair(t)
				createNoted(t, p.a, "sb1")
				p.offer(t, "sb1")
				b := p.out(t, "sb1")
				cut(t, &p.b, step, func() { moveStep[struct{}](t, p.b, "sb1", "in", arrival(b)) })
				settled(t, p, onB)
			})
		}
		t.Run("B in in, which is asked again: "+step, func(t *testing.T) {
			p := newMovePair(t)
			createNoted(t, p.a, "sb1")
			p.offer(t, "sb1")
			b := p.out(t, "sb1")
			cut(t, &p.b, step, func() { moveStep[struct{}](t, p.b, "sb1", "in", arrival(b)) })
			mustStep[struct{}](t, p.b, "sb1", "in", arrival(b))
			settled(t, p, true)
		})
	}
	for _, onB := range []bool{false, true} {
		t.Run(fmt.Sprintf("both after in, then on B: %v", onB), func(t *testing.T) {
			p := newMovePair(t)
			createNoted(t, p.a, "sb1")
			p.offer(t, "sb1")
			mustStep[struct{}](t, p.b, "sb1", "in", arrival(p.out(t, "sb1")))
			p.a, p.b = p.a.restart(t), p.b.restart(t)
			for _, n := range []keptNode{p.a, p.b} {
				if m := n.moves.list(); m["sb1"] != moveID {
					t.Errorf("%s says it is in %v", n.ID(), m)
				}
				if code, body := execOn(t, n, "sb1", "true"); code != http.StatusServiceUnavailable || !strings.Contains(body, `"moving"`) {
					t.Errorf("%s before the settle: %d %s", n.ID(), code, body)
				}
			}
			settled(t, p, onB)
		})
		for _, step := range []string{"settled", "moved away, but for the mark"} {
			t.Run(fmt.Sprintf("in settle: %s, on B: %v", step, onB), func(t *testing.T) {
				p := newMovePair(t)
				createNoted(t, p.a, "sb1")
				p.offer(t, "sb1")
				mustStep[struct{}](t, p.b, "sb1", "in", arrival(p.out(t, "sb1")))
				yours := step == "settled"
				n := &p.a
				if onB == yours {
					n = &p.b
				}
				cut(t, n, step, func() {
					moveStep[proto.MoveSettled](t, *n, "sb1", "settle", proto.MoveSettle{MoveID: moveID, Yours: yours})
				})
				settled(t, p, onB)
			})
		}
	}
}

// Whatever a cut move left on disk, a start deletes no snapshot for it: that may be
// the other node's.
func TestMarkOfAMoveKeepsItsSnapshot(t *testing.T) {
	d := newHostDisk(t)
	private := func(c *Config, _ *keptRuntime) { c.SnapshotsPrivate = true }
	n := startMover(t, "n1", d, newKeptMachine(t), private)
	ids := []string{"mark", "both"}
	for _, id := range ids {
		if _, err := n.cfg.Snapshots.Put(t.Context(), "sandboxes/"+id+"/hibernate/mem.bin", strings.NewReader("of the other node")); err != nil {
			t.Fatal(err)
		}
		if err := n.records.saveMark(id, &moveMark{Move: moveID, To: "n1", In: true, State: proto.StateRunning}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(n.records.path("both", staleSuffix), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = startMover(t, "n1", d, newKeptMachine(t), private)
	for _, id := range ids {
		if left := blobs(t, n.Node, "sandboxes/"+id+"/"); len(left) != 1 {
			t.Errorf("%s: its snapshot has %v", id, left)
		}
	}
	if m := n.moves.list(); len(m) != 0 {
		t.Errorf("in moves without a record: %v", m)
	}
	// On a store that others use too, what has no mark any more is let alone.
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = startMover(t, "n1", d, newKeptMachine(t))
	if left := blobs(t, n.Node, "sandboxes/both/"); len(left) != 1 {
		t.Errorf("at the next start: its snapshot has %v", left)
	}
}

func TestMoveCallsMayBeRepeated(t *testing.T) {
	p := newMovePair(t)
	createNoted(t, p.a, "sb1")
	p.offer(t, "sb1")
	p.offer(t, "sb1")
	p.out(t, "sb1")
	b := p.out(t, "sb1")
	mustStep[struct{}](t, p.b, "sb1", "in", arrival(b))
	mustStep[struct{}](t, p.b, "sb1", "in", arrival(b))
	for range 2 {
		if s := settle(t, p.b, "sb1", true); s.State != proto.StateRunning {
			t.Errorf("settled on B: %+v", s)
		}
		if s := settle(t, p.a, "sb1", false); s.State != "" {
			t.Errorf("settled on A: %+v", s)
		}
	}
	// One that comes late doesn't put the old state over the sandbox.
	if _, code, body := moveStep[struct{}](t, p.b, "sb1", "in", arrival(b)); code != http.StatusConflict {
		t.Errorf("in after the settle: %d %s", code, body)
	}
	usableOn(t, "sb1", p.b, p.a)
	for _, n := range []keptNode{p.a, p.b} {
		if s := settle(t, n, "never-heard-of", false); s.State != "" || s.Error != "" {
			t.Errorf("a sandbox that %s never had: %+v", n.ID(), s)
		}
	}
	// Another move that wants it meanwhile.
	createNoted(t, p.a, "sb2")
	p.offer(t, "sb2")
	p.out(t, "sb2")
	for step, req := range map[string]any{
		"out": proto.MoveOut{MoveID: "mv_2", To: "n2", Key: moveKey}, "ask": proto.MoveAsk{MoveID: "mv_2"},
		"settle": proto.MoveSettle{MoveID: "mv_2"}, "in": proto.MoveIn{MoveID: "mv_2", Key: moveKey, State: proto.StateRunning},
	} {
		if _, code, body := moveStep[struct{}](t, p.a, "sb2", step, req); code != http.StatusConflict || !strings.Contains(body, proto.CodeMoveUnable) {
			t.Errorf("%s of another move: %d %s", step, code, body)
		}
	}
	settle(t, p.b, "sb2", false)
	settle(t, p.a, "sb2", true)
	usableOnA := func() {
		if code, out := execOn(t, p.a, "sb2", "cat $HOME/note"); code != http.StatusOK || out != "kept\n" {
			t.Errorf("after a move that was given up: %d %q", code, out)
		}
	}
	usableOnA()
	if n := p.b.moves.places(""); n != 0 {
		t.Errorf("B still holds %d places", n)
	}
}

// Nothing but the settle does anything to a sandbox that moves.
func TestNobodyUsesASandboxThatMoves(t *testing.T) {
	p := newMovePair(t)
	createNoted(t, p.a, "sb1")
	p.offer(t, "sb1")
	if m := p.b.moves.list(); m["sb1"] != moveID {
		t.Errorf("the node that holds a place says %v", m)
	}
	mustStep[struct{}](t, p.b, "sb1", "in", arrival(p.out(t, "sb1")))
	for _, n := range []keptNode{p.a, p.b} {
		if held := heldIDs(t, n.Node); !slices.Equal(held, []string{"sb1"}) {
			t.Errorf("%s holds %v", n.ID(), held)
		}
		if st := n.states(); len(st) != 0 {
			t.Errorf("%s tells the states %v", n.ID(), st)
		}
		for _, c := range []struct{ method, path string }{
			{"GET", ""}, {"DELETE", ""}, {"PATCH", ""}, {"POST", "/pause"}, {"POST", "/resume"}, {"POST", "/expire-idle"},
			{"POST", "/wake-ahead?asked=1"}, {"PUT", "/suspension"}, {"DELETE", "/suspension"}, {"GET", "/history"},
			{"PUT", "/leases/x"}, {"POST", "/rebuild"}, {"POST", "/fork"}, {"POST", "/snapshot"}, {"PUT", "/egress"},
			{"GET", "/auth/claude"}, {"POST", "/guest/v1/exec"}, {"GET", "/guest/v1/pty"}, {"GET", "/preview/80/"},
		} {
			body := &readsNothing{t: t}
			w := httptest.NewRecorder()
			n.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), c.method, "/internal/v1/sandboxes/sb1"+c.path, body))
			if w.Code != http.StatusServiceUnavailable || w.Header().Get(proto.HeaderMoving) != "1" || !strings.Contains(w.Body.String(), `"code":"moving"`) {
				t.Errorf("%s %s on %s: %d %s", c.method, c.path, n.ID(), w.Code, w.Body)
			}
		}
		if code, body := callNode(t, n.Handler(), "DELETE", "/internal/v1/snapshots?prefix=sandboxes/sb1/", nil); code != http.StatusServiceUnavailable {
			t.Errorf("delete of its snapshots on %s: %d %s", n.ID(), code, body)
		}
		for what, err := range map[string]error{
			"destroy": n.Destroy(t.Context(), "sb1"), "idle": n.ExpireIdle(t.Context(), "sb1", time.Nanosecond),
			"egress": n.SetEgress("sb1", proto.EgressPolicy{}),
		} {
			if !errors.Is(err, errMoving) {
				t.Errorf("%s on %s: %v", what, n.ID(), err)
			}
		}
		n.reap(t.Context())
		if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1"}); err == nil {
			t.Errorf("%s made another one with its id", n.ID())
		}
	}
	if b := p.b.storedBytes(); len(b) != 0 {
		t.Errorf("the reaper of B counts what is not its own yet: %v", b)
	}
	// Neither does a node that stops.
	for _, n := range []*keptNode{&p.a, &p.b} {
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		*n = n.startAgain(t, n.disk.state)
	}
	settle(t, p.b, "sb1", true)
	settle(t, p.a, "sb1", false)
	usableOn(t, "sb1", p.b, p.a)
}

// readsNothing is the body of a request that has to be sent to another node.
type readsNothing struct{ t *testing.T }

func (r *readsNothing) Read([]byte) (int, error) {
	r.t.Error("the body of a refused request was read")
	return 0, io.EOF
}

func TestMoveWaitsForWhatIsOpen(t *testing.T) {
	p := newMovePair(t)
	createNoted(t, p.a, "sb1")
	srv := httptest.NewServer(p.a.Handler())
	defer srv.Close()
	defer srv.CloseClientConnections() // first: Close waits for a command that still runs
	start := func(shell string) chan int {
		ended := make(chan int, 1)
		b, _ := json.Marshal(proto.ExecRequest{Shell: shell})
		go func() {
			resp, err := http.Post(srv.URL+"/internal/v1/sandboxes/sb1/guest/v1/exec", "application/json", bytes.NewReader(b))
			if err != nil {
				ended <- 0
				return
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			ended <- resp.StatusCode
		}()
		for deadline := time.Now().Add(10 * time.Second); len(p.a.moves.openOf("sb1")) == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the command did not begin")
			}
		}
		return ended
	}

	// A long one: the sandbox stays, and the command goes on.
	go1 := filepath.Join(t.TempDir(), "go")
	long := start("while [ ! -e " + go1 + " ]; do sleep 0.02; done")
	if o := mustStep[proto.MoveOffer](t, p.a, "sb1", "ask", proto.MoveAsk{MoveID: moveID}); o.Open["exec"] != 1 {
		t.Errorf("the offer says %v is open", o.Open)
	}
	out := proto.MoveOut{MoveID: moveID, To: "n2", Key: moveKey}
	if _, code, body := moveStep[proto.MoveBundle](t, p.a, "sb1", "out", out); code != http.StatusConflict || !strings.Contains(body, proto.CodeMoveBusy) || !strings.Contains(body, "exec: 1") {
		t.Errorf("out with a command: %d %s", code, body)
	}
	if m := p.a.moves.list(); len(m) != 0 {
		t.Errorf("it is still in %v", m)
	}
	if code, out := execOn(t, p.a, "sb1", "cat $HOME/note"); code != http.StatusOK || out != "kept\n" {
		t.Errorf("after a move that could not be: %d %q", code, out)
	}
	if err := os.WriteFile(go1, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := <-long; code != http.StatusOK {
		t.Errorf("the command that was open: %d", code)
	}

	// A short one is waited for, a long one is cut with Force.
	p.a.moveGrace = 10 * time.Second
	short := start("sleep 0.1")
	p.offer(t, "sb1")
	p.out(t, "sb1")
	if code := <-short; code != http.StatusOK {
		t.Errorf("a short command: %d", code)
	}
	settle(t, p.a, "sb1", true)
	p.a.moveGrace = 50 * time.Millisecond
	cut := start("sleep 60")
	out.Force = true
	b := mustStep[proto.MoveBundle](t, p.a, "sb1", "out", out)
	<-cut
	mustStep[struct{}](t, p.b, "sb1", "in", arrival(b))
	settle(t, p.b, "sb1", true)
	settle(t, p.a, "sb1", false)
	usableOn(t, "sb1", p.b, p.a)
	h, err := p.b.ExecHistory("sb1")
	if err != nil || !slices.ContainsFunc(h, func(r proto.ExecRecord) bool { return r.Shell == "sleep 60" && r.State == proto.ExecInterrupted }) {
		t.Errorf("the history does not have the command that was cut: %+v %v", h, err)
	}
}

// Each request during a move is done once, or refused as a whole.
func TestRequestsDuringAMoveAreDoneOnceOrNotAtAll(t *testing.T) {
	p := newMovePair(t)
	createNoted(t, p.a, "sb1")
	p.a.moveGrace = 10 * time.Second
	p.offer(t, "sb1")
	var done, refused atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for refused.Load() == 0 {
				switch code, body := execOn(t, p.a, "sb1", "echo x >> $HOME/note"); {
				case code == http.StatusOK:
					done.Add(1)
				case code == http.StatusServiceUnavailable && strings.Contains(body, `"moving"`):
					refused.Add(1)
				default:
					t.Errorf("%d %s", code, body)
					refused.Add(1)
				}
			}
		}()
	}
	for deadline := time.Now().Add(20 * time.Second); done.Load() < 10 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	b := p.out(t, "sb1")
	wg.Wait()
	mustStep[struct{}](t, p.b, "sb1", "in", arrival(b))
	settle(t, p.b, "sb1", true)
	settle(t, p.a, "sb1", false)
	if _, out := execOn(t, p.b, "sb1", "cat $HOME/note"); strings.Count(out, "x\n") != int(done.Load()) {
		t.Errorf("%d commands were done, and %d are in the file", done.Load(), strings.Count(out, "x\n"))
	}
}

func TestNodeThatCantTakeASandboxSaysWhy(t *testing.T) {
	for _, c := range []struct {
		name, code, want string
		change           func(*Config, *keptRuntime)
	}{
		{"another CPU template", proto.CodeMoveUnable, "CPU template", func(_ *Config, rt *keptRuntime) { rt.cpu = "T2" }},
		{"another version", proto.CodeMoveUnable, "another version", func(_ *Config, rt *keptRuntime) { rt.host.Version = "2" }},
		{"another runtime", proto.CodeMoveUnable, "runtime", func(c *Config, rt *keptRuntime) { c.Runtime = namedRuntime{rt} }},
		{"a runtime that can't", proto.CodeMoveUnable, "can't move", func(c *Config, rt *keptRuntime) { c.Runtime = rt.hookRuntime }},
		{"no store", proto.CodeMoveUnable, "no snapshot store", func(c *Config, _ *keptRuntime) { c.Snapshots = nil }},
		{"another store", proto.CodeMoveUnable, "not the same", func(c *Config, _ *keptRuntime) {
			c.Snapshots = must(snapshot.NewDisk(t.TempDir()))
		}},
		{"an old copy of the store", proto.CodeMoveUnable, "not the same", func(c *Config, _ *keptRuntime) {
			c.Snapshots = must(snapshot.NewDisk(t.TempDir()))
			must(c.Snapshots.Put(t.Context(), "sandboxes/sb1/move-probe", strings.NewReader("of a move before")))
		}},
		{"no memory", proto.CodeMoveFull, "memory", func(_ *Config, rt *keptRuntime) {
			rt.room = func() runtime.Room { return runtime.Room{DiskBytes: 1 << 50, MemoryBytes: 1 << 20} }
		}},
		{"no disk", proto.CodeMoveFull, "disk", func(_ *Config, rt *keptRuntime) {
			rt.room = func() runtime.Room { return runtime.Room{DiskBytes: 1 << 30, MemoryBytes: 1 << 50} }
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newMovePair(t)
			createNoted(t, p.a, "sb1")
			b := startMover(t, "n3", hostDisk{t.TempDir(), p.a.disk.snaps}, newKeptMachine(t), c.change)
			o := mustStep[proto.MoveOffer](t, p.a, "sb1", "ask", proto.MoveAsk{MoveID: moveID})
			_, code, body := moveStep[struct{}](t, b, "sb1", "reserve", proto.MoveReserve{MoveID: moveID, Needs: o.Needs})
			if code != http.StatusConflict || !strings.Contains(body, `"`+c.code+`"`) || !strings.Contains(body, c.want) {
				t.Errorf("reserve: %d %s", code, body)
			}
			if n := b.moves.places(""); n != 0 {
				t.Errorf("it holds %d places", n)
			}
			// It changed after the reserve.
			g := mustStep[proto.MoveBundle](t, p.a, "sb1", "out", proto.MoveOut{MoveID: moveID, To: "n3", Key: moveKey})
			if _, code, body = moveStep[struct{}](t, b, "sb1", "in", arrival(g)); code != http.StatusConflict {
				t.Errorf("in: %d %s", code, body)
			}
			if c.name != "no store" && len(b.moves.list()) != 0 {
				t.Errorf("it is in %v", b.moves.list())
			}
			settle(t, b, "sb1", false)
			if s := settle(t, p.a, "sb1", true); s.State != proto.StateRunning {
				t.Errorf("back on A: %+v", s)
			}
			usableOn(t, "sb1", p.a, b)
		})
	}
	t.Run("a record that needs what it doesn't know", func(t *testing.T) {
		p := newMovePair(t)
		createNoted(t, p.a, "sb1")
		var o proto.MoveOffer
		var g proto.MoveBundle
		withRequired(t, []string{"egress.intercept_tls"}, func() {
			o = p.offer(t, "sb1")
			g = p.out(t, "sb1")
		})
		if _, code, body := moveStep[struct{}](t, p.b, "sb1", "reserve", proto.MoveReserve{MoveID: moveID, Needs: o.Needs}); code != http.StatusConflict || !strings.Contains(body, "egress.intercept_tls") {
			t.Errorf("reserve: %d %s", code, body)
		}
		if _, code, body := moveStep[struct{}](t, p.b, "sb1", "in", arrival(g)); code != http.StatusConflict || !strings.Contains(body, "egress.intercept_tls") {
			t.Errorf("in: %d %s", code, body)
		}
	})
}

// namedRuntime is one of another name.
type namedRuntime struct{ *keptRuntime }

func (namedRuntime) Name() string { return "otherfake" }

func TestMoveHoldsAPlace(t *testing.T) {
	p := newMovePair(t)
	createNoted(t, p.a, "sb1")
	createNoted(t, p.a, "sb2")
	p.b.cfg.Capacity = 1
	p.offer(t, "sb1")
	if _, err := p.b.Create(t.Context(), proto.NodeCreateRequest{ID: "other"}); err == nil || !strings.Contains(err.Error(), "full") {
		t.Errorf("a create took the place that is held: %v", err)
	}
	o := mustStep[proto.MoveOffer](t, p.a, "sb2", "ask", proto.MoveAsk{MoveID: moveID})
	if _, code, body := moveStep[struct{}](t, p.b, "sb2", "reserve", proto.MoveReserve{MoveID: moveID, Needs: o.Needs}); code != http.StatusConflict || !strings.Contains(body, proto.CodeMoveFull) {
		t.Errorf("a second place: %d %s", code, body)
	}
	mustStep[struct{}](t, p.b, "sb1", "in", arrival(p.out(t, "sb1")))
	settle(t, p.b, "sb1", true)
	settle(t, p.a, "sb1", false)

	// One that is given up, and one that is forgotten.
	p.b.cfg.Capacity = 2
	mustStep[struct{}](t, p.b, "sb2", "reserve", proto.MoveReserve{MoveID: moveID, Needs: o.Needs})
	settle(t, p.b, "sb2", false)
	if n := p.b.moves.places(""); n != 0 {
		t.Errorf("%d places are held after the settle", n)
	}
	mustStep[struct{}](t, p.b, "sb2", "reserve", proto.MoveReserve{MoveID: moveID, Needs: o.Needs})
	r := p.b.moves.reserved["sb2"]
	r.Until = time.Now().Add(-time.Second)
	p.b.moves.reserved["sb2"] = r
	if _, err := p.b.Create(t.Context(), proto.NodeCreateRequest{ID: "other"}); err != nil {
		t.Errorf("a place that was held for too long: %v", err)
	}
}

func TestWhatCantLeaveSaysWhy(t *testing.T) {
	p := newMovePair(t)
	createNoted(t, p.a, "sb1")
	ask := func(n keptNode, id string) string {
		t.Helper()
		_, code, body := moveStep[proto.MoveOffer](t, n, id, "ask", proto.MoveAsk{MoveID: moveID})
		return fmt.Sprintf("%d %s", code, body)
	}
	if got := ask(p.a, "nothing"); !strings.HasPrefix(got, "404") {
		t.Error(got)
	}
	bad := "its record is bad"
	p.a.entry(t, "sb1").badRecord.Store(&bad)
	if got := ask(p.a, "sb1"); !strings.HasPrefix(got, "409") || !strings.Contains(got, proto.CodeMoveUnable) {
		t.Error(got)
	}
	n := startMover(t, "n4", hostDisk{t.TempDir(), t.TempDir()}, newKeptMachine(t), func(c *Config, rt *keptRuntime) { c.Runtime = rt.hookRuntime })
	mustCreate(t, n.Node, "sb1")
	if got := ask(n, "sb1"); !strings.HasPrefix(got, "409") || !strings.Contains(got, "can't move") {
		t.Error(got)
	}
}

// What a guest answers is its own, but for the header that makes the gateway look
// for the sandbox elsewhere.
func TestGuestCantSayThatItMoves(t *testing.T) {
	snaps := t.TempDir()
	n := startMover(t, "n1", hostDisk{t.TempDir(), snaps}, newKeptMachine(t), func(_ *Config, rt *keptRuntime) {
		rt.wrap = func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/v1/files") {
					h.ServeHTTP(w, r)
					return
				}
				w.Header().Set(proto.HeaderMoving, "1")
				w.Header().Set("X-Its-Own", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				io.WriteString(w, `{"code":"moving"}`)
			})
		}
	})
	mustCreate(t, n.Node, "sb1")
	w := httptest.NewRecorder()
	n.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/internal/v1/sandboxes/sb1/guest/v1/files", nil))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("X-Its-Own") != "1" {
		t.Fatalf("not the answer of the guest: %d %v", w.Code, w.Header())
	}
	if _, there := w.Header()[http.CanonicalHeaderKey(proto.HeaderMoving)]; there {
		t.Error("the guest said that its sandbox moves")
	}
}

func TestSandboxThatDoesNotWakeAfterItsMoveStaysAsleep(t *testing.T) {
	p := newMovePair(t)
	createNoted(t, p.a, "sb1")
	p.offer(t, "sb1")
	mustStep[struct{}](t, p.b, "sb1", "in", arrival(p.out(t, "sb1")))
	p.b.rt.onRestore = func(context.Context, string) error { return errors.New("secret of the host") }
	s := settle(t, p.b, "sb1", true)
	if s.State != proto.StateHibernated || s.Error == "" || strings.Contains(s.Error, "secret") {
		t.Errorf("settled: %+v", s)
	}
	settle(t, p.a, "sb1", false)
	p.b.rt.onRestore = nil
	usableOn(t, "sb1", p.b, p.a)
}

// No session of an agent is in the snapshot, also when the node hibernates nothing
// by itself, and it is there again afterwards.
func TestMovedSandboxHasItsSessions(t *testing.T) {
	for _, after := range []time.Duration{time.Hour, 0} {
		for _, state := range []string{proto.StateRunning, proto.StatePaused} {
			t.Run(fmt.Sprintf("%s, hibernates after %v", state, after), func(t *testing.T) {
				p := newMovePair(t)
				p.a.cfg.HibernateAfter, p.b.cfg.HibernateAfter = after, after
				createWithAuth(t, p.a.Node, "sb1")
				if state == proto.StatePaused {
					if _, err := p.a.Pause(t.Context(), "sb1"); err != nil {
						t.Fatal(err)
					}
				}
				p.a.rt.onSnapshot = func(context.Context, string, string) error {
					if got := guestAuth(p.a.rt.hookRuntime, "sb1"); got != "" {
						t.Errorf("at the snapshot the guest has %q", got)
					}
					return nil
				}
				p.b.rt.afterRestore = nil
				p.move(t, "sb1")
				if _, err := p.b.Resume(t.Context(), "sb1"); err != nil {
					t.Fatal(err)
				}
				if got := guestAuth(p.b.rt.hookRuntime, "sb1"); got != `{"t":"one"}` {
					t.Errorf("after the move it has %q", got)
				}
			})
		}
	}
}

// A failure on the way out leaves the sandbox as it was.
func TestMoveThatFailsOnTheWayOut(t *testing.T) {
	for _, state := range []string{proto.StateRunning, proto.StatePaused} {
		for _, step := range []string{"snapshot", "record", "mark"} {
			t.Run(state+", "+step, func(t *testing.T) {
				p := newMovePair(t)
				createNoted(t, p.a, "sb1")
				if state == proto.StatePaused {
					if _, err := p.a.Pause(t.Context(), "sb1"); err != nil {
						t.Fatal(err)
					}
				}
				saves := p.a.rt.onSnapshot
				undo := func() {}
				switch step {
				case "snapshot":
					p.a.rt.onSnapshot = func(context.Context, string, string) error { return errors.New("the disk is full") }
				case "record":
					p.a.records.atStep = func(s string) {
						if s == "record in a temporary file" {
							for _, f := range must(filepath.Glob(filepath.Join(p.a.records.dir, recordTmp+"*"))) {
								os.Remove(f)
							}
						}
					}
				case "mark":
					mark := p.a.records.path("sb1", markSuffix)
					os.MkdirAll(mark+"/x", 0o700)
					undo = func() { os.RemoveAll(mark) }
				}
				if _, code, body := moveStep[proto.MoveBundle](t, p.a, "sb1", "out", proto.MoveOut{MoveID: moveID, To: "n2", Key: moveKey}); code == http.StatusOK {
					t.Fatalf("out: %d %s", code, body)
				}
				p.a.rt.onSnapshot, p.a.records.atStep = saves, nil
				undo()
				if m := p.a.moves.list(); len(m) != 0 {
					t.Errorf("still in %v", m)
				}
				if s, err := p.a.Get("sb1"); err != nil || s.State != state {
					t.Errorf("after it: %+v %v, want it %s", s, err, state)
				}
				if state == proto.StatePaused {
					if _, err := p.a.Resume(t.Context(), "sb1"); err != nil {
						t.Fatal(err)
					}
				}
				usableOn(t, "sb1", p.a, p.b)
				if s := p.move(t, "sb1"); s.State != proto.StateRunning {
					t.Errorf("the next move: %+v", s)
				}
				usableOn(t, "sb1", p.b, p.a)
			})
		}
	}
}

// The process of a node may change between any two steps of a move.
func TestHandoverDuringAMove(t *testing.T) {
	next := func(t *testing.T, k keptNode) keptNode {
		t.Helper()
		l := handOver(t, k)
		keepNotes(l.next.rt, k.disk.snaps)
		l.next.moveGrace = k.moveGrace
		// What a gateway that doesn't know the new process yet sends to the old one.
		return l.next
	}
	t.Run("A, between out and settle", func(t *testing.T) {
		for _, onB := range []bool{true, false} {
			p := newMovePair(t)
			createNoted(t, p.a, "sb1")
			p.offer(t, "sb1")
			b := p.out(t, "sb1")
			old := p.a
			p.a = next(t, p.a)
			if m := p.a.moves.list(); m["sb1"] != moveID {
				t.Errorf("the new process is in %v", m)
			}
			if code, body := execOn(t, old, "sb1", "true"); code != http.StatusServiceUnavailable || !strings.Contains(body, `"moving"`) {
				t.Errorf("through the old process: %d %s", code, body)
			}
			mustStep[struct{}](t, p.b, "sb1", "in", arrival(b))
			settle(t, p.b, "sb1", onB)
			settle(t, p.a, "sb1", !onB)
			if onB {
				usableOn(t, "sb1", p.b, p.a)
				p.a = next(t, p.a)
				if code, _ := execOn(t, p.a, "sb1", "true"); code != http.StatusServiceUnavailable {
					t.Errorf("the new process forgot that it moved away: %d", code)
				}
			} else {
				usableOn(t, "sb1", p.a, p.b)
			}
		}
	})
	t.Run("B, after each step", func(t *testing.T) {
		snaps := t.TempDir()
		p := movePair{
			startMover(t, "n0", hostDisk{t.TempDir(), snaps}, newKeptMachine(t)),
			startMover(t, "n1", hostDisk{t.TempDir(), snaps}, newKeptMachine(t)), // as handOver calls the next one
		}
		createNoted(t, p.a, "sb1")
		p.offer(t, "sb1")
		p.b = next(t, p.b)
		if n := p.b.moves.places(""); n != 1 {
			t.Errorf("the new process holds %d places", n)
		}
		b := p.out(t, "sb1")
		mustStep[struct{}](t, p.b, "sb1", "in", arrival(b))
		p.b = next(t, p.b)
		if code, _ := execOn(t, p.b, "sb1", "true"); code != http.StatusServiceUnavailable {
			t.Errorf("an arriving sandbox in the new process: %d", code)
		}
		settle(t, p.b, "sb1", true)
		settle(t, p.a, "sb1", false)
		usableOn(t, "sb1", p.b, p.a)
	})
}

// A bundle opens only where it should, and nothing of it gets into a log.
func TestMoveBundleIsSealed(t *testing.T) {
	p := newMovePair(t)
	createNoted(t, p.a, "sb1")
	p.offer(t, "sb1")
	b := p.out(t, "sb1")
	if bytes.Contains(b.Sealed, []byte(testEnvSecret)) || bytes.Contains(b.Sealed, []byte("PRIVATE KEY")) {
		t.Fatal("the bundle can be read")
	}
	other := startMover(t, "n3", hostDisk{t.TempDir(), p.a.disk.snaps}, newKeptMachine(t))
	bad := arrival(b)
	bad.Key = bytes.Repeat([]byte("k"), 32)
	damaged := arrival(b)
	damaged.Sealed = bytes.Clone(b.Sealed)
	damaged.Sealed[len(damaged.Sealed)/2] ^= 1
	move := arrival(b)
	move.MoveID = "mv_2"
	for name, c := range map[string]struct {
		n  keptNode
		id string
		in proto.MoveIn
	}{
		"another node": {other, "sb1", arrival(b)}, "another key": {p.b, "sb1", bad}, "damaged": {p.b, "sb1", damaged},
		"another move": {p.b, "sb1", move}, "another sandbox": {p.b, "sb2", arrival(b)},
	} {
		if _, code, body := moveStep[struct{}](t, c.n, c.id, "in", c.in); code != http.StatusConflict || !strings.Contains(body, "can't open") {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	mustStep[struct{}](t, p.b, "sb1", "in", arrival(b))
	settle(t, p.b, "sb1", true)
	settle(t, p.a, "sb1", false)
	for _, n := range []keptNode{p.a, p.b, other} {
		for _, secret := range []string{testEnvSecret, testCredSecret, string(moveKey), "PRIVATE KEY"} {
			if strings.Contains(n.log.String(), secret) {
				t.Errorf("the log of %s has %q", n.ID(), secret)
			}
		}
	}
}

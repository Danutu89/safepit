package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// What the owner of a sandbox may do, as far as the node has to see to it
// (proto.NodeGuard). The gateway says it, and says all of it again when anything
// changes.
//
// The next process of the node has it from a file of its own, as with the
// commands of run.go: a node from before would refuse a record with a field that
// it doesn't know, and with it the sandbox.
//
//	<StateDir>/guards/<id>.json

const (
	guardsDirName = "guards"
	guardSuffix   = ".json"
)

// noStartError refuses what would start a sandbox whose owner may start none.
type noStartError struct{ why proto.StartsBlocked }

func (e *noStartError) Error() string { return e.why.Message }

// mayStart is why e can't be started now. What runs already may be started again
// for a rebuild, a new size or a move. Caller holds e.op.
func (e *entry) mayStart() error {
	if e.guard.NoStart == nil || e.state.get() == proto.StateRunning || e.rebuilding() != nil || e.goesOn {
		return nil
	}
	return &noStartError{*e.guard.NoStart}
}

// SetGuard has g hold for a sandbox from now on.
func (n *Node) SetGuard(ctx context.Context, id string, g proto.NodeGuard) (*proto.NodeSandbox, error) {
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	old, idle, clock, cpu := e.guard, e.idle.IdlePauseSec, e.clock.saved(), e.cpu
	undo := func(err error) error { // the gateway tries again
		e.guard, e.idle.IdlePauseSec, e.cpu = old, idle, cpu
		e.clock.take(clock, old.MaxRun)
		e.out.set(old.Egress)
		return err
	}
	if own := g.IdlePauseSec; own != nil && *own != idle {
		e.idle.IdlePauseSec = *own
		if err := n.recordPause(e); err != nil { // the records have it
			return nil, undo(err)
		}
	}
	g.IdlePauseSec = nil
	if !same(old.MaxRun, g.MaxRun) {
		e.clock.begin(time.Now(), g.MaxRun)
	}
	e.guard = g
	e.cpuGuard(old.CPU, g.CPU)
	e.out.set(g.Egress)
	if err := n.saveGuard(e); err != nil {
		return nil, undo(err)
	}
	if !same(old.Egress, g.Egress) {
		n.askOlder(MsgRate, handoverRate{id, g.Egress})
	}
	n.showIdle(e)
	if old.CPU != nil || g.CPU != nil {
		n.holdCPU(ctx, e, time.Now())
	}
	return n.view(e), nil
}

func same[T comparable](a, b *T) bool { return a == b || a != nil && b != nil && *a == *b }

// showIdle notes after how long e is paused, once somebody set anything about
// that. Caller holds e.op, or is the only one that knows e.
func (n *Node) showIdle(e *entry) {
	if e.idle.IdlePauseSec == 0 && e.guard.IdlePause == nil {
		e.shownIdle.Store(nil)
		return
	}
	sec := int(n.pauseAfter(e) / time.Second)
	if sec == 0 {
		sec = proto.NeverPause
	}
	e.shownIdle.Store(&sec)
}

func (n *Node) handleGuard(w http.ResponseWriter, r *http.Request) {
	var g proto.NodeGuard
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&g); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s, err := n.SetGuard(r.Context(), r.PathValue("id"), g)
	n.reply(w, r, s, err)
}

// ---- On disk ----

func (n *Node) guardPath(id string) string {
	return filepath.Join(filepath.Dir(n.records.dir), guardsDirName, id+guardSuffix)
}

type savedGuard struct {
	proto.NodeGuard
	savedClock
	CPUUse   *savedCPU      `json:"cpu_use,omitempty"`
	Outgoing *savedOutgoing `json:"outgoing,omitempty"`
}

// saveGuard writes down what holds for e, or removes what is there when that is
// nothing. Caller holds e.op.
func (n *Node) saveGuard(e *entry) error { return n.writeGuard(e.id, e.guardNow()) }

// guardNow is what the next process, or another node, has to know. Caller holds
// e.op.
func (e *entry) guardNow() savedGuard {
	g := savedGuard{NodeGuard: e.guard, savedClock: e.clock.saved(), Outgoing: e.out.saved()}
	if e.guard.CPU != nil || e.cpu.Shown != nil {
		cpu := e.cpu
		g.CPUUse = &cpu
	}
	return g
}

// takeGuard gives e what guardNow said. Caller holds e.op, or is the only one
// that knows e.
func (n *Node) takeGuard(e *entry, g savedGuard) {
	e.guard = g.NodeGuard
	e.clock.take(g.savedClock, g.MaxRun)
	e.out.set(g.Egress)
	e.out.take(g.Outgoing)
	n.showIdle(e)
	if g.CPUUse != nil {
		e.cpu = *g.CPUUse
		e.shownCPU.Store(e.cpu.Shown)
	}
}

func (n *Node) writeGuard(id string, g savedGuard) error {
	if n.records == nil || n.records.err != nil || !validRecordID(id) {
		return nil // then the sandbox ends with this process
	}
	if n.moved() {
		return nil // the file is the next process's
	}
	path := n.guardPath(id)
	if g == (savedGuard{}) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return n.records.write(path, b)
}

// dropGuard forgets what holds for a sandbox that has ended. Caller holds e.op.
func (n *Node) dropGuard(e *entry) {
	if err := n.writeGuard(e.id, savedGuard{}); err != nil {
		n.log.Warn("could not remove what holds for a sandbox that is gone", "sandbox", e.id, "err", err)
	}
}

// findGuards gives the sandboxes that New took back what holds for them, and
// deletes the files of the others as findRuns does.
func (n *Node) findGuards() {
	if n.records == nil || n.records.err != nil {
		return
	}
	dir := filepath.Dir(n.guardPath("x"))
	files, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			n.log.Warn("can't read what holds for the sandboxes", "dir", dir, "err", err)
		}
		return
	}
	for _, f := range files {
		path := filepath.Join(dir, f.Name())
		if id, ok := strings.CutSuffix(f.Name(), guardSuffix); ok && !strings.HasPrefix(f.Name(), recordTmp) {
			if e, here := n.get(id); here {
				var g savedGuard
				b, err := os.ReadFile(path)
				if err == nil {
					err = json.Unmarshal(b, &g)
				}
				if err == nil {
					n.takeGuard(e, g)
				} else {
					n.log.Warn("what holds for a sandbox can't be read", "sandbox", id, "err", err)
				}
				continue
			}
			if _, err := os.Stat(n.records.path(id, recordSuffix)); err == nil {
				continue
			}
		}
		n.ownLater(func() {
			if err := os.Remove(path); err != nil {
				n.log.Warn("could not remove what holds for a lost sandbox", "file", f.Name(), "err", err)
			}
		})
	}
}

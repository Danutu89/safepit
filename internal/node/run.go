package node

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

// A sandbox can be made to run one command (NodeCreateRequest.Run). The node
// starts it before the sandbox is anybody's, asks the guest how it goes with
// each tick of the reaper, and tells the gateway when it has ended. With on_exit
// it then pauses the sandbox, and the gateway deletes it when its time comes.
//
// So that the next process of the node knows of it, what is known is in a file
// of its own beside the records of the sandbox: a node from before would refuse
// a record with a field that it doesn't know. The command and what it reads are
// not in there.
//
//	<StateDir>/runs/<id>.json

const (
	runsDirName = "runs"
	runSuffix   = ".json"
)

type sandboxRun struct {
	// shown is what is known of the command, nil without one. What it points to
	// never changes. Written with entry.op held.
	shown atomic.Pointer[proto.SandboxRun]

	// The rest under entry.op.

	// began is the start in the time of the guest, which tells the process from
	// another one with its number after the machine started again.
	began time.Time
	// pause: the command has ended, and the sandbox has to be paused for it.
	pause   bool
	silence silence
}

type savedRun struct {
	Run   proto.SandboxRun `json:"run"`
	Began time.Time        `json:"began"`
	Pause bool             `json:"pause,omitempty"`
}

// runError is why the command of a new sandbox can't be started.
type runError string

func (e runError) Error() string { return string(e) }

const errStillRuns = conflictError("the command that the sandbox was made to run has not ended")

// startRun starts the command of a new sandbox. The error of one that can't be
// started is a runError. Caller holds e.op.
func (n *Node) startRun(ctx context.Context, e *entry, req *proto.RunRequest) error {
	if req == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, firstCallTimeout)
	defer cancel()
	exec := req.Exec()
	exec.Stdin = "" // not for the history, which doesn't look at it either
	body, _ := json.Marshal(exec)
	rec := n.recordExec(e, body, byIn(ctx))
	exec.Stdin = req.Stdin
	at := time.Now().UTC()
	res, err := e.guestCli.Start(ctx, exec, time.Duration(min(req.TimeoutMs, maxRunTimeoutMs))*time.Millisecond)
	var refused *guest.StatusError
	switch {
	case errors.Is(err, guest.ErrNoTimeLimit):
		return runError("run: the template of this sandbox is too old for timeout_ms: update it")
	case errors.As(err, &refused) && refused.Code == http.StatusBadRequest:
		return runError("run: " + refused.Message)
	case err != nil:
		return err
	case res.PID == 0:
		return runError("run: " + res.Error)
	}
	rec.background(res.PID)
	p, err := e.process(ctx, res.PID)
	if err != nil {
		return err
	}
	if p == nil {
		return errors.New("node: the guest doesn't know the command that it just started")
	}
	e.run.began = p.StartedAt
	e.run.shown.Store(&proto.SandboxRun{State: proto.RunRunning, PID: res.PID, StartedAt: at, OnExit: req.OnExit})
	n.saveRun(e)
	return nil
}

// maxRunTimeoutMs is more than any sandbox lives, and fits a time.Duration.
const maxRunTimeoutMs = 1 << 42

// process asks the guest for one of its background processes, nil if it has none
// with that number.
func (e *entry) process(ctx context.Context, pid int) (*proto.Process, error) {
	list, err := e.guestCli.Procs(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].PID == pid {
			return &list[i], nil
		}
	}
	return nil, nil
}

// lookAtRun finds out whether the command of a sandbox that runs has ended.
// Caller holds e.op.
func (n *Node) lookAtRun(ctx context.Context, e *entry) error {
	r := e.run.shown.Load()
	if r == nil || r.State != proto.RunRunning || e.state.get() != proto.StateRunning {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, guestCallTimeout)
	defer cancel()
	p, err := e.process(ctx, r.PID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	next := *r
	next.ExitedAt = &now
	switch {
	case p == nil || !p.StartedAt.Equal(e.run.began):
		next.State, next.Error = proto.RunInterrupted, "the machine of the sandbox started again"
	case p.Running:
		return nil
	default:
		next.State, next.ExitCode, next.OOMKilled, next.TimedOut = proto.RunExited, &p.ExitCode, p.OOMKilled, p.TimedOut
		// While no node was there to see it. The clock is the sandbox's to set, and
		// its end depends on this.
		if p.EndedAt != nil {
			if at := r.StartedAt.Add(max(p.EndedAt.Sub(p.StartedAt), 0)); at.Before(now) {
				next.ExitedAt = &at
			}
		}
	}
	n.runIs(ctx, e, next, now)
	return nil
}

// runIs notes how the command of e ended. Caller holds e.op.
func (n *Node) runIs(ctx context.Context, e *entry, next proto.SandboxRun, now time.Time) {
	e.run.shown.Store(&next)
	e.run.pause = next.OnExit != nil
	n.queue(ctx, e, proto.NodeEvent{Type: proto.EventSandboxExited, At: now, Run: &next})
	n.saveRun(e)
	args := []any{"sandbox", e.id, "state", next.State}
	if next.ExitCode != nil {
		args = append(args, "exit_code", *next.ExitCode)
	}
	n.log.InfoContext(ctx, "the command of a sandbox has ended", args...)
}

// tendRun is the reaper's part for a sandbox that runs. It reports whether it
// paused it. Caller holds e.op.
func (n *Node) tendRun(ctx context.Context, e *entry, now time.Time) bool {
	r := e.run.shown.Load()
	if r == nil {
		return false
	}
	if r.State == proto.RunRunning && !now.Before(e.run.silence.next) {
		err := n.lookAtRun(ctx, e)
		if ctx.Err() != nil {
			return false
		}
		if err != nil {
			if e.run.silence.grow(now, time.Now()) {
				n.log.WarnContext(ctx, "the guest doesn't say how the command of the sandbox goes", "sandbox", e.id, "err", err)
			}
			return false
		}
		e.run.silence = silence{}
	}
	// Who uses it at this moment is let finish.
	if !e.run.pause || e.open.Load() > 0 || e.leases.active(e, now) {
		return false
	}
	if err := n.pauseLocked(ctx, e); err != nil {
		n.log.WarnContext(ctx, "a sandbox whose command has ended is not paused", "sandbox", e.id, "err", err)
		return false
	}
	e.setPausedBy(proto.PausedByExit)
	n.keep(e)
	n.tell(ctx, e, proto.EventSandboxPaused, proto.PausedByExit)
	return true
}

// pausedAfterRun notes that e is paused, for whatever reason: once its command
// has ended that is only done once, and who wakes the sandbox then can use it.
// Caller holds e.op.
func (n *Node) pausedAfterRun(e *entry) {
	if e.run.pause {
		e.run.pause = false
		n.saveRun(e)
	}
}

// refuseWhileRun is the error for what would copy or replace a sandbox whose
// command has not ended. Caller holds e.op.
func (n *Node) refuseWhileRun(ctx context.Context, e *entry) error {
	if err := n.lookAtRun(ctx, e); err != nil {
		n.log.DebugContext(ctx, "the guest doesn't say how the command of the sandbox goes", "sandbox", e.id, "err", err)
	}
	if r := e.run.shown.Load(); r != nil && r.State == proto.RunRunning {
		return errStillRuns
	}
	return nil
}

// ---- On disk ----

func (n *Node) runPath(id string) string {
	return filepath.Join(filepath.Dir(n.records.dir), runsDirName, id+runSuffix)
}

// saveRun writes down what is known of the command of e. Caller holds e.op.
func (n *Node) saveRun(e *entry) {
	if n.records == nil || n.records.err != nil || !validRecordID(e.id) {
		return
	}
	path := n.runPath(e.id)
	b, err := json.Marshal(savedRun{Run: *e.run.shown.Load(), Began: e.run.began, Pause: e.run.pause})
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err == nil {
		err = writeDurable(path, b, os.Rename)
	}
	if err != nil {
		n.log.Warn("the next start of the node will not know how the command of a sandbox went", "sandbox", e.id, "err", err)
	}
}

// dropRun forgets the command of a sandbox that has ended. Caller holds e.op.
func (n *Node) dropRun(e *entry) {
	if e.run.shown.Load() == nil || n.records == nil || !validRecordID(e.id) {
		return
	}
	if err := os.Remove(n.runPath(e.id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		n.log.Warn("could not remove what is known of the command of a sandbox", "sandbox", e.id, "err", err)
	}
}

// findRuns gives the sandboxes that New took back what is known of their
// commands, and deletes the files of the others as findHistories does.
func (n *Node) findRuns() {
	if n.records == nil || n.records.err != nil {
		return
	}
	dir := filepath.Dir(n.runPath("x"))
	files, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			n.log.Warn("can't read what is known of the commands of the sandboxes", "dir", dir, "err", err)
		}
		return
	}
	for _, f := range files {
		path := filepath.Join(dir, f.Name())
		if id, ok := strings.CutSuffix(f.Name(), runSuffix); ok && !strings.HasPrefix(f.Name(), recordTmp) {
			if e, here := n.get(id); here {
				var s savedRun
				b, err := os.ReadFile(path)
				if err == nil {
					err = json.Unmarshal(b, &s)
				}
				if err != nil || s.Run.State == "" {
					// The gateway sees that this sandbox has none any more.
					n.log.Warn("what is known of the command of a sandbox can't be read", "sandbox", id, "err", err)
					continue
				}
				e.run.began, e.run.pause = s.Began, s.Pause
				e.run.shown.Store(&s.Run)
				continue
			}
			if _, err := os.Stat(n.records.path(id, recordSuffix)); err == nil {
				continue
			}
		}
		n.ownLater(func() {
			if err := os.Remove(path); err != nil {
				n.log.Warn("could not remove what is known of the command of a lost sandbox", "file", f.Name(), "err", err)
			}
		})
	}
}

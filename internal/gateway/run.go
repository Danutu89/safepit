package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A sandbox that is made to run one command (CreateSandboxRequest.Run). The node
// starts the command and tells how it ended; the record of the sandbox has that,
// and with on_exit when the sandbox is deleted for it.
//
// What the command reads goes to the node and is not kept: neither here, nor in
// a log or an error, nor as a plain hash of the request (see fingerprint).

const (
	// runLateFor is how long a node is asked to tell the end of a command again,
	// because the record of its sandbox isn't written yet. After that the gateway
	// that made it is gone.
	runLateFor = 30 * time.Second
	// runCheckEvery is how often the commands on a node are compared with the
	// records: an event can get lost with a disk, or go to a replica that is too
	// old for it.
	runCheckEvery = time.Minute

	runKeyLabel = "sp run request v1"
)

func checkRun(r *proto.RunRequest) error {
	if r == nil {
		return nil
	}
	switch {
	case (len(r.Cmd) == 0) == (r.Shell == ""):
		return badBody("run needs either cmd or shell")
	case len(r.Cmd) > 0 && r.Cmd[0] == "":
		return badBody("run.cmd: the program is missing")
	case r.TimeoutMs < 0:
		return badBody("run.timeout_ms can't be negative; omit it for none")
	case r.OnExit != nil && (r.OnExit.DeleteAfterSec < 0 || r.OnExit.DeleteAfterSec > proto.MaxDeleteAfterSec):
		return badBody("run.on_exit.delete_after_sec must be from 0 to %d", proto.MaxDeleteAfterSec)
	}
	return nil
}

// canRun leaves the nodes that start a command with a sandbox, if there is one.
func canRun(r *proto.RunRequest, nodes []store.Node) ([]store.Node, error) {
	if r == nil {
		return nodes, nil
	}
	able := slices.DeleteFunc(slices.Clone(nodes), func(n store.Node) bool { return !nodeCan(n, proto.NodeFeatureRun) })
	if len(able) == 0 && len(nodes) > 0 {
		return nil, errNoRunNode
	}
	return able, nil
}

var errNoRunNode = &apiError{code: http.StatusConflict, kind: proto.CodeNodeTooOld, msg: "no node is new enough for run; update the nodes"}

// runOf is what the record of sb says about its command, nil without one.
func runOf(sb store.Sandbox) *proto.SandboxRun {
	if sb.Run == "" {
		return nil
	}
	var r proto.SandboxRun
	if json.Unmarshal([]byte(sb.Run), &r) != nil {
		return nil
	}
	return &r
}

func encodeRun(r proto.SandboxRun) string {
	r.StartedAt = r.StartedAt.UTC().Truncate(time.Microsecond)
	if r.ExitedAt != nil {
		at := r.ExitedAt.UTC().Truncate(time.Microsecond)
		r.ExitedAt = &at
	}
	b, err := json.Marshal(r)
	if err != nil {
		panic(err) // strings, numbers and times
	}
	return string(b)
}

func isRunning(sb store.Sandbox) bool {
	r := runOf(sb)
	return r != nil && r.State == proto.RunRunning
}

// refuseWhileRun is the error for what would copy or replace a sandbox whose
// command has not ended. The node has the last word.
func refuseWhileRun(sb store.Sandbox) error {
	if isRunning(sb) {
		return &apiError{code: http.StatusConflict, msg: "the command that the sandbox was made to run has not ended"}
	}
	return nil
}

// recordRun writes down that the command of a new sandbox runs, before the
// sandbox is anybody's.
func (s *Server) recordRun(ctx context.Context, sb *store.Sandbox, ns proto.NodeSandbox) error {
	if ns.Run == nil {
		return errNoRunNode // it was exchanged for an older one a moment ago
	}
	run := encodeRun(*ns.Run)
	ctx = context.WithoutCancel(ctx)
	err := s.recorded(func() error { return s.cfg.Store.SetSandboxRun(ctx, sb.ID, store.RunChange{To: run}) })
	if err == nil {
		sb.Run = run
	}
	return err
}

// runEnded writes down how the command of sb ended, says so, and sees to it that
// the sandbox is deleted if it was made for that. Only the first one to tell
// counts, on any replica. Caller holds the event lock of sb.
func (s *Server) runEnded(ctx context.Context, sb store.Sandbox, how proto.SandboxRun, ne proto.NodeEvent) error {
	r := runOf(sb)
	if r == nil || r.State != proto.RunRunning || how.State != proto.RunExited && how.State != proto.RunInterrupted {
		return nil
	}
	now := time.Now().UTC()
	next := proto.SandboxRun{State: how.State, PID: r.PID, StartedAt: r.StartedAt, OnExit: r.OnExit, Error: cleanReason(how.Error), ExitedAt: &now}
	if at := how.ExitedAt; at != nil && at.Before(now) {
		next.ExitedAt = at
	}
	if next.ExitedAt.Before(r.StartedAt) {
		next.ExitedAt = &r.StartedAt
	}
	if how.State == proto.RunInterrupted && how.Reason == proto.RunMaxRun {
		next.Reason = how.Reason
	}
	if how.State == proto.RunExited {
		next.ExitCode, next.OOMKilled, next.TimedOut = how.ExitCode, how.OOMKilled, how.TimedOut
	}
	c := store.RunChange{From: sb.Run, To: encodeRun(next)}
	if r.OnExit != nil {
		end := next.ExitedAt.Add(time.Duration(r.OnExit.DeleteAfterSec) * time.Second).UTC().Truncate(time.Microsecond)
		c.End = &end
	}
	sb.Run = c.To
	ne.Type, ne.Reason, ne.Run = proto.EventSandboxExited, "", runOf(sb)
	c.Events = []store.Event{aboutSandbox(sb, ne)}
	if err := s.cfg.Store.SetSandboxRun(ctx, sb.ID, c); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil // somebody else was first, or it is deleted
		}
		return err
	}
	if c.End != nil && !c.End.After(now) {
		go s.deleteEnded(sb.ID)
	}
	return s.emit(ctx, sb, ne)
}

// deleteEnded deletes a sandbox at once whose time came with the end of its
// command. If that fails, the reaper does it.
func (s *Server) deleteEnded(id string) {
	ctx, cancel := context.WithTimeout(s.baseCtx, reaperDestroyTimeout)
	defer cancel()
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	if err == nil && (sb.EndReason != store.EndExited || sb.ExpiresAt == nil || sb.ExpiresAt.After(time.Now()) || sb.OwnerSuspendedAt != nil) {
		return
	}
	if err == nil {
		err = s.destroySandbox(ctx, sb, sb.EndReason)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) && s.baseCtx.Err() == nil {
		s.log.WarnContext(ctx, "a sandbox whose command has ended is left to the reaper", "sandbox", id, "err", err)
	}
}

// runLost is runEnded for a sandbox that is lost: nobody knows how far its
// command came.
func (s *Server) runLost(ctx context.Context, sb store.Sandbox) {
	if !isRunning(sb) {
		return
	}
	defer s.eventLocks.lock(sb.ID)()
	how := proto.SandboxRun{State: proto.RunInterrupted, Error: lostError(sb).Error()}
	if err := s.runEnded(ctx, sb, how, newEvent(ctx, "", "")); err != nil {
		s.log.WarnContext(ctx, "the end of the command of a lost sandbox is not recorded, will retry", "sandbox", sb.ID, "err", err)
	}
}

// checkRuns compares the commands on a node with the records, once in
// runCheckEvery.
func (s *Server) checkRuns(ctx context.Context, nodeID string) error {
	now := time.Now()
	if last, ok := s.runChecks.Load(nodeID); ok && now.Sub(last.(time.Time)) < runCheckEvery {
		return nil
	}
	list, err := s.cfg.Store.ListNodeSandboxes(ctx, nodeID)
	if err != nil {
		return err
	}
	list = slices.DeleteFunc(list, func(sb store.Sandbox) bool { return !canBeLost(sb) || !isRunning(sb) })
	if len(list) == 0 {
		s.runChecks.Store(nodeID, now)
		return nil
	}
	// One that was exchanged for an older one doesn't know them, and they may run.
	if n, err := s.cfg.Store.GetNode(ctx, nodeID); err != nil || !nodeCan(n, proto.NodeFeatureRun) {
		return err
	}
	nc, err := s.resolveNode(ctx, nodeID)
	if err != nil {
		return err
	}
	var held []proto.NodeSandbox
	if err := nc.do(ctx, http.MethodGet, "/internal/v1/sandboxes", nil, &held); err != nil {
		return err
	}
	byID := make(map[string]proto.NodeSandbox, len(held))
	for _, ns := range held {
		byID[ns.ID] = ns
	}
	for _, sb := range list {
		ns, ok := byID[sb.ID]
		if !ok || ns.Run != nil && ns.Run.State == proto.RunRunning {
			continue // checkHeld sees to the first
		}
		how := proto.SandboxRun{State: proto.RunInterrupted, Error: "its node no longer knows the command"}
		if ns.Run != nil {
			how = *ns.Run
		}
		if err := s.lockedRunEnded(ctx, sb, how); err != nil {
			return fmt.Errorf("the end of the command of %s: %w", sb.ID, err)
		}
	}
	s.runChecks.Store(nodeID, now)
	return nil
}

func (s *Server) lockedRunEnded(ctx context.Context, sb store.Sandbox, how proto.SandboxRun) error {
	defer s.eventLocks.lock(sb.ID)()
	return s.runEnded(ctx, sb, how, newEvent(ctx, "", ""))
}

// fingerprint is what is kept of a request with an Idempotency-Key, to know it
// again. One that can have a secret in it is hashed with a key: whoever reads
// the database can't try out what it was.
func (s *Server) fingerprint(method, path string, body []byte) string {
	request := method + " " + path + "\n" + string(body)
	var req struct {
		Run json.RawMessage `json:"run"`
	}
	if json.Unmarshal(body, &req) == nil && len(req.Run) > 0 {
		return derivedKey(s.runKey, request)
	}
	return store.HashKey(request)
}

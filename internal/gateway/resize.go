package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// toldSize is the size that ev is about, when it can be one.
func toldSize(ev proto.NodeEvent) *proto.Size {
	s := ev.Size
	if ev.Type != proto.EventSandboxResized || s == nil || s.VCPUs < 1 || s.VCPUs > proto.MaxVCPUs ||
		s.MemoryMiB < 1 || s.MemoryMiB > proto.MaxMemoryMiB || s.DiskMiB < 1 || s.DiskMiB > proto.MaxDiskMiB {
		return nil
	}
	return s
}

// withNode is sb with what only its node knows.
func withNode(c caller, sb store.Sandbox, ns proto.NodeSandbox) proto.Sandbox {
	out := c.show(sb)
	out.Rebuild, out.NextSize, out.PauseReason, out.RunEndsAt, out.CPULimit = ns.Rebuild, ns.NextSize, ns.PauseReason, ns.RunEndsAt, ns.CPULimit
	out.BurstVCPUs = ns.BurstVCPUs
	out.SizeRevert = ns.SizeRevert
	if ns.StateReason != "" {
		out.StateReason = cleanReason(ns.StateReason)
	}
	if ns.IdlePauseSec != nil {
		out.IdlePauseSec = *ns.IdlePauseSec
	}
	if ns.Size != nil {
		out.Size = ns.Size
	}
	return out
}

// handleResize changes the size of a sandbox: 200 when all that could be done
// now is done, 202 when it restarts, which a GET of the sandbox tells about.
func (s *Server) handleResize(w http.ResponseWriter, r *http.Request) {
	sb, nc, away := s.loadSandbox(r)
	if away != nil && (sb.ID == "" || sb.State == proto.StateLost) {
		s.writeErr(w, r, away)
		return
	}
	upd, err := updateRequest(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if upd.IdlePauseSec != nil && away != nil {
		s.writeErr(w, r, away)
		return
	}
	if upd.Name != nil || upd.TimeoutSec != nil || upd.IdlePauseSec != nil { // the node has no part in the first two
		if sb, err = s.change(r.Context(), callerOf(r), sb, nc, upd); err != nil {
			s.writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, callerOf(r).show(sb))
		return
	}
	if away != nil {
		s.writeErr(w, r, away)
		return
	}
	ns, err := s.resize(r.Context(), callerOf(r), &sb, nc, upd.ResizeRequest)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	code := http.StatusOK
	if upd.Restart {
		code = http.StatusAccepted
	}
	writeJSON(w, code, withNode(callerOf(r), sb, ns))
}

// resize gives sb, on the node nc, the size of req, and returns what the node says
// of it then. A restart goes on after that.
func (s *Server) resize(ctx context.Context, c caller, sb *store.Sandbox, nc *nodeConn, req proto.ResizeRequest) (ns proto.NodeSandbox, err error) {
	if err := s.mayGrow(ctx, c, *sb, nc, req); err != nil {
		return ns, err
	}
	if req.RevertAfterSec != 0 {
		// An older node would make it larger for good.
		on, err := s.cfg.Store.GetNode(ctx, sb.NodeID)
		if err != nil {
			return ns, s.storeErr(err)
		}
		if !nodeCan(on, proto.NodeFeatureRevert) {
			return ns, &apiError{code: http.StatusConflict, kind: proto.CodeNodeTooOld, msg: "node " + nc.id + " is too old for revert_after_sec: upgrade it"}
		}
	}
	if req.DiskMiB != 0 || req.Restart || req.RevertAfterSec != 0 { // the node has to wake it for that
		if err := s.awake(ctx, c.own, nc, *sb); err != nil {
			return ns, err
		}
	}
	err = nc.do(ctx, http.MethodPatch, "/internal/v1/sandboxes/"+sb.ID, req, &ns)
	// The route of an older node has other methods, or its mux knows no such path.
	if ae := (*apiError)(nil); errors.As(err, &ae) && ae.code == http.StatusMethodNotAllowed {
		err = &apiError{code: http.StatusConflict, msg: "node " + nc.id + " is older than this server and can't resize: upgrade it"}
	}
	if err != nil {
		return ns, err
	}
	if ns.State != "" && ns.State != sb.State { // more disk wakes it
		sb.State = ns.State
		s.recordState(ctx, *sb, *sb, "resize")
	} else {
		s.usage(ctx, *sb, "resize")
	}
	s.noteSize(ctx, sb, ns.Size)
	return ns, nil
}

// change gives sb, on the node nc, the name, the end and the idle time that upd
// has, all or none of them, and returns it as it is now.
func (s *Server) change(ctx context.Context, c caller, sb store.Sandbox, nc *nodeConn, upd proto.UpdateSandboxRequest) (store.Sandbox, error) {
	ch := store.SandboxChange{Name: upd.Name}
	if upd.Name != nil && *upd.Name != "" {
		if err := checkSandboxName(*upd.Name); err != nil {
			return sb, err
		}
	}
	if upd.TimeoutSec != nil {
		err := checkTimeout(*upd.TimeoutSec, "send 0")
		if err != nil {
			return sb, err
		}
		ch.Expires = true
		if ch.ExpiresAt, err = c.laterExpiry(sb, *upd.TimeoutSec, time.Now()); err != nil {
			return sb, err
		}
	}
	var n store.Node
	if upd.IdlePauseSec != nil {
		sec, on, err := s.newIdlePause(ctx, c, sb, *upd.IdlePauseSec)
		if err != nil {
			return sb, err
		}
		ch.IdlePauseSec, n = &sec, on
	}
	if err := s.cfg.Store.ChangeSandbox(ctx, sb.ID, ch); errors.Is(err, store.ErrNotFound) {
		return sb, &apiError{code: http.StatusConflict, msg: "sandbox " + sb.ID + " is being deleted"}
	} else if err != nil {
		return sb, s.storeErr(err)
	}
	if ch.IdlePauseSec != nil { // the next call must find it there
		if err := s.tellGuard(context.WithoutCancel(ctx), n, nc, sb); err != nil && !errors.Is(err, errNotTold) {
			s.log.WarnContext(ctx, "a node was not told after how long a sandbox is paused, will retry", "sandbox", sb.ID, "node", sb.NodeID, "err", err)
		}
	}
	return s.ownSandbox(ctx, c, sb.ID)
}

// checkSandboxName is for people to read, in lists too.
func checkSandboxName(name string) error {
	odd := func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }
	if !storableText(name) || strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > proto.MaxSandboxName || strings.ContainsFunc(name, odd) {
		return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("name must be 1 to %d characters on one line", proto.MaxSandboxName)}
	}
	return nil
}

// mayGrow refuses to make sb larger than its owner's sandboxes may be. One that
// is larger already can shrink, or stay as it is.
func (s *Server) mayGrow(ctx context.Context, c caller, sb store.Sandbox, nc *nodeConn, req proto.ResizeRequest) error {
	now, err := s.sized(ctx, c, sb, nc, false)
	if err != nil {
		return err
	}
	grown := func(to, from int) int {
		if to > from {
			return to
		}
		return 0
	}
	return ownerErr(c.limits().CheckSize(grown(req.VCPUs, now.VCPUs), grown(req.MemoryMiB, now.MemoryMiB), grown(req.DiskMiB, now.DiskMiB)))
}

// sizeBody is a proto.ResizeRequest that tells 0 from nothing.
type sizeBody struct {
	VCPUs     *int `json:"vcpus"`
	MemoryMiB *int `json:"memory_mib"`
	DiskMiB   *int `json:"disk_mib"`
	Restart   bool `json:"restart"`
	Revert    *int `json:"revert_after_sec"`
}

// request checks all that doesn't depend on the node.
func (b sizeBody) request() (req proto.ResizeRequest, err error) {
	if err := checkSize(b.VCPUs, b.MemoryMiB, b.DiskMiB); err != nil {
		return req, err
	}
	if s := b.Revert; s != nil {
		if *s < proto.MinRevertAfterSec || *s > proto.MaxRevertAfterSec {
			return req, badBody("revert_after_sec must be from %d to %d", proto.MinRevertAfterSec, proto.MaxRevertAfterSec)
		}
		if b.Restart {
			return req, badBody("revert_after_sec is for a size that needs no restart: leave out one of the two")
		}
	}
	of := func(v *int) int {
		if v == nil {
			return 0
		}
		return *v
	}
	return proto.ResizeRequest{VCPUs: of(b.VCPUs), MemoryMiB: of(b.MemoryMiB), DiskMiB: of(b.DiskMiB), Restart: b.Restart, RevertAfterSec: of(b.Revert)}, nil
}

// updateRequest reads the body and checks all that doesn't depend on the node.
// The policy of an API key has no limit on sizes, as for a create: it decides
// which sandboxes the key may touch at all (mayUse).
func updateRequest(r *http.Request) (proto.UpdateSandboxRequest, error) {
	bad := func(format string, args ...any) (proto.UpdateSandboxRequest, error) {
		return proto.UpdateSandboxRequest{}, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf(format, args...)}
	}
	var body struct {
		sizeBody
		Name       *string `json:"name"`
		TimeoutSec *int    `json:"timeout_sec"`
		IdlePause  *int    `json:"idle_pause_sec"`
	}
	if err := decodeBody(r, &body); err != nil {
		return proto.UpdateSandboxRequest{}, err
	}
	size, err := body.request()
	if err != nil {
		return proto.UpdateSandboxRequest{}, err
	}
	req := proto.UpdateSandboxRequest{ResizeRequest: size, Name: body.Name, TimeoutSec: body.TimeoutSec, IdlePauseSec: body.IdlePause}
	resizes, about := req.ResizeRequest != (proto.ResizeRequest{}), req.Name != nil || req.TimeoutSec != nil || req.IdlePauseSec != nil
	if resizes && about {
		return bad("send name, timeout_sec and idle_pause_sec in one request, and vcpus, memory_mib, disk_mib, restart and revert_after_sec in another")
	}
	if !resizes && !about {
		return bad("nothing to change: send name, timeout_sec or idle_pause_sec, or at least one of vcpus, memory_mib, disk_mib, restart, revert_after_sec")
	}
	return req, nil
}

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

// withNode is sb with what only its node knows.
func withNode(c caller, sb store.Sandbox, ns proto.NodeSandbox) proto.Sandbox {
	out := c.show(sb)
	out.Rebuild, out.NextSize, out.PauseReason, out.RunEndsAt, out.CPULimit = ns.Rebuild, ns.NextSize, ns.PauseReason, ns.RunEndsAt, ns.CPULimit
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
	req := upd.ResizeRequest
	if err := s.mayGrow(r.Context(), callerOf(r), sb, nc, req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	if req.DiskMiB != 0 || req.Restart { // the node has to wake it for that
		if err := s.awake(r.Context(), callerOf(r).own, nc, sb); err != nil {
			s.writeErr(w, r, err)
			return
		}
	}
	var ns proto.NodeSandbox
	err = nc.do(r.Context(), http.MethodPatch, "/internal/v1/sandboxes/"+sb.ID, req, &ns)
	// The route of an older node has other methods, or its mux knows no such path.
	if ae := (*apiError)(nil); errors.As(err, &ae) && ae.code == http.StatusMethodNotAllowed {
		err = &apiError{code: http.StatusConflict, msg: "node " + nc.id + " is older than this server and can't resize: upgrade it"}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if ns.State != "" && ns.State != sb.State { // more disk wakes it
		sb.State = ns.State
		s.recordState(r.Context(), sb, sb, "resize")
	} else {
		s.usage(r.Context(), sb, "resize")
	}
	s.noteSize(r.Context(), &sb, ns.Size)
	code := http.StatusOK
	if req.Restart {
		code = http.StatusAccepted
	}
	writeJSON(w, code, withNode(callerOf(r), sb, ns))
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

// updateRequest reads the body and checks all that doesn't depend on the node.
// The policy of an API key has no limit on sizes, as for a create: it decides
// which sandboxes the key may touch at all (mayUse).
func updateRequest(r *http.Request) (proto.UpdateSandboxRequest, error) {
	bad := func(format string, args ...any) (proto.UpdateSandboxRequest, error) {
		return proto.UpdateSandboxRequest{}, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf(format, args...)}
	}
	var body struct { // to tell 0 from nothing
		VCPUs      *int    `json:"vcpus"`
		MemoryMiB  *int    `json:"memory_mib"`
		DiskMiB    *int    `json:"disk_mib"`
		Restart    bool    `json:"restart"`
		Name       *string `json:"name"`
		TimeoutSec *int    `json:"timeout_sec"`
		IdlePause  *int    `json:"idle_pause_sec"`
	}
	if err := decodeBody(r, &body); err != nil {
		return proto.UpdateSandboxRequest{}, err
	}
	req := proto.UpdateSandboxRequest{ResizeRequest: proto.ResizeRequest{Restart: body.Restart}, Name: body.Name, TimeoutSec: body.TimeoutSec, IdlePauseSec: body.IdlePause}
	if err := checkSize(body.VCPUs, body.MemoryMiB, body.DiskMiB); err != nil {
		return proto.UpdateSandboxRequest{}, err
	}
	for to, given := range map[*int]*int{&req.VCPUs: body.VCPUs, &req.MemoryMiB: body.MemoryMiB, &req.DiskMiB: body.DiskMiB} {
		if given != nil {
			*to = *given
		}
	}
	size, about := req.ResizeRequest != (proto.ResizeRequest{}), req.Name != nil || req.TimeoutSec != nil || req.IdlePauseSec != nil
	if size && about {
		return bad("send name, timeout_sec and idle_pause_sec in one request, and vcpus, memory_mib, disk_mib and restart in another")
	}
	if !size && !about {
		return bad("nothing to change: send name, timeout_sec or idle_pause_sec, or at least one of vcpus, memory_mib, disk_mib, restart")
	}
	return req, nil
}

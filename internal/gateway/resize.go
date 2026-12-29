package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// withNode is sb with what only its node knows.
func withNode(c caller, sb store.Sandbox, ns proto.NodeSandbox) proto.Sandbox {
	out := c.show(sb)
	out.Rebuild, out.NextSize, out.PauseReason = ns.Rebuild, ns.NextSize, ns.PauseReason
	if ns.Size != nil {
		out.Size = ns.Size
	}
	return out
}

// handleResize changes the size of a sandbox: 200 when all that could be done
// now is done, 202 when it restarts, which a GET of the sandbox tells about.
func (s *Server) handleResize(w http.ResponseWriter, r *http.Request) {
	sb, nc, err := s.loadSandbox(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	req, err := resizeRequest(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if err := s.mayGrow(r.Context(), callerOf(r), sb, nc, req); err != nil {
		s.writeErr(w, r, err)
		return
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

// resizeRequest reads the body and checks all that doesn't depend on the node.
// The policy of an API key has no limit on sizes, as for a create: it decides
// which sandboxes the key may touch at all (mayUse).
func resizeRequest(r *http.Request) (proto.ResizeRequest, error) {
	bad := func(format string, args ...any) (proto.ResizeRequest, error) {
		return proto.ResizeRequest{}, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf(format, args...)}
	}
	var body struct { // to tell 0 from nothing
		VCPUs     *int `json:"vcpus"`
		MemoryMiB *int `json:"memory_mib"`
		DiskMiB   *int `json:"disk_mib"`
		Restart   bool `json:"restart"`
	}
	if err := decodeBody(r, &body); err != nil {
		return proto.ResizeRequest{}, err
	}
	req := proto.ResizeRequest{Restart: body.Restart}
	for _, f := range []struct {
		name     string
		given    *int
		to       *int
		min, max int
	}{
		{"vcpus", body.VCPUs, &req.VCPUs, 1, proto.MaxVCPUs},
		{"memory_mib", body.MemoryMiB, &req.MemoryMiB, proto.MinMemoryMiB, proto.MaxMemoryMiB},
		{"disk_mib", body.DiskMiB, &req.DiskMiB, proto.MinDiskMiB, proto.MaxDiskMiB},
	} {
		if f.given == nil {
			continue
		}
		if *f.given < f.min || *f.given > f.max {
			return bad("%s must be from %d to %d", f.name, f.min, f.max)
		}
		*f.to = *f.given
	}
	if req == (proto.ResizeRequest{}) {
		return bad("nothing to change: send at least one of vcpus, memory_mib, disk_mib, restart")
	}
	return req, nil
}

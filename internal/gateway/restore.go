package gateway

import (
	"cmp"
	"context"
	"net/http"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// restoreSandbox puts the files of a snapshot, and its memory if it has any, in
// the place of those of sb, which findSandbox returned with its node nc. All
// else about the sandbox stays, but its template: that is the snapshot's.
func (s *Server) restoreSandbox(ctx context.Context, c caller, sb store.Sandbox, nc *nodeConn, ref string) (store.Sandbox, error) {
	if ref == "" {
		return store.Sandbox{}, &apiError{code: http.StatusBadRequest, msg: "snapshot is required: the id or the name of one"}
	}
	if err := cmp.Or(refuseWhileRun(sb), refuseVolumes(sb, "a snapshot can't be restored in the place of a sandbox with a volume: delete the sandbox, and create one from the snapshot with the volume")); err != nil {
		return store.Sandbox{}, err
	}
	conflict := func(msg string) (store.Sandbox, error) {
		return store.Sandbox{}, &apiError{code: http.StatusConflict, msg: msg}
	}
	sn, err := s.readySnapshot(ctx, c, ref)
	if err != nil {
		return store.Sandbox{}, err
	}
	if sb.AgentAuth != "" {
		return conflict("a sandbox with agent_auth can't be restored: its session is not in the snapshot")
	}
	if isDesktop(sn.TemplateID) && sb.PreviewAuth == "public" {
		return conflict("the snapshot has a desktop and the preview of the sandbox is public: whoever opens it would control the sandbox")
	}
	node, err := s.cfg.Store.GetNode(ctx, sb.NodeID)
	if err != nil {
		return store.Sandbox{}, err
	}
	if !snapshotOn(sn, node) {
		return conflict("the snapshot " + sn.Name + " is on the node " + sn.NodeID + " and the sandbox on " + sb.NodeID + ", which can't use it: create a new sandbox from the snapshot")
	}
	if _, err := s.fits(ctx, c, sb, nc, false); err != nil {
		return store.Sandbox{}, err
	}
	// Without the client: a sandbox that changed has to be recorded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancel()
	var ns proto.NodeSandbox
	if err := nc.do(ctx, http.MethodPost, "/internal/v1/sandboxes/"+sb.ID+"/restore", proto.NodeInPlaceRequest{SnapshotID: sn.ID}, &ns); err != nil {
		return store.Sandbox{}, tooOld(nc, err, "restore a sandbox")
	}
	sb.State, sb.TemplateID = ns.State, sn.TemplateID
	return s.recordState(ctx, sb, sb, "restore")
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	var req proto.RestoreRequest
	if err := decodeBody(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	sb, nc, err := s.loadSandbox(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if sb, err = s.restoreSandbox(r.Context(), callerOf(r), sb, nc, req.Snapshot); err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, callerOf(r).show(sb))
}

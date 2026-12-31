package gateway

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/oci"
	"github.com/Danutu89/safepit/internal/openset"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// importSnapshot starts to make a snapshot out of a public image and returns its
// record: the download takes minutes, so it goes on by itself.
func (s *Server) importSnapshot(ctx context.Context, c caller, req proto.ImportSnapshotRequest) (store.Snapshot, error) {
	if c.policy != nil {
		// The registry is reached from the node, outside of the key's egress.
		return store.Snapshot{}, &apiError{code: http.StatusForbidden, msg: "a key with a policy can't import images"}
	}
	if c.own != nil && c.own.StartsBlocked != nil { // the image becomes a sandbox for a moment
		return store.Snapshot{}, blockedErr(*c.own.StartsBlocked)
	}
	if err := checkSnapshotName(req.Name); err != nil {
		return store.Snapshot{}, err
	}
	ref, err := oci.ParseRef(req.Image)
	if err != nil {
		return store.Snapshot{}, &apiError{code: http.StatusBadRequest, msg: err.Error()}
	}
	if err := cmp.Or(checkSize(given(req.VCPUs), given(req.MemoryMiB), given(req.DiskMiB)),
		ownerErr(c.limits().CheckSize(req.VCPUs, req.MemoryMiB, req.DiskMiB))); err != nil {
		return store.Snapshot{}, err
	}
	template := cmp.Or(req.Template, s.cfg.DefaultTemplate)
	unknown := &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("unknown template %q", template)}
	if !storableText(template) {
		return store.Snapshot{}, unknown
	}
	if _, err := s.cfg.Store.GetTemplate(ctx, template); errors.Is(err, store.ErrNotFound) {
		return store.Snapshot{}, unknown
	} else if err != nil {
		return store.Snapshot{}, err
	}
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return store.Snapshot{}, err
	}
	on, err := sideFor(c.owner, "", nil, nodes)
	if err != nil {
		return store.Snapshot{}, err
	}
	active, err := s.activeByNode(ctx)
	if err != nil {
		return store.Snapshot{}, err
	}
	n, err := s.choose(ctx, func(connected func(string) bool) (store.Node, error) {
		return Pick(nodes, on, active, connected, "", time.Now())
	})
	if err != nil {
		return store.Snapshot{}, err
	}
	nc, err := s.resolveNode(ctx, n.ID)
	if err != nil {
		return store.Snapshot{}, err
	}
	sn := store.Snapshot{
		ID: newID("snap"), OwnerID: c.owner, Name: req.Name, APIKeyID: c.keyID, NodeID: n.ID, Runtime: n.Runtime,
		TemplateID: template, RootOnly: true, Image: ref.String(), State: proto.SnapshotCreating,
		VCPUs: req.VCPUs, MemoryMiB: req.MemoryMiB, DiskMiB: req.DiskMiB,
	}
	if err := s.newSnapshot(ctx, c, sn); err != nil {
		return store.Snapshot{}, err
	}
	if cur, err := s.cfg.Store.GetSnapshot(ctx, c.owner, sn.ID); err == nil {
		sn = cur
	}
	done := s.open.Begin(openset.Other, true) // nobody else ends it
	go func() {
		defer done()
		s.runImport(nc, sn, proto.NodeImportRequest{Image: ref.String(), Template: template, DiskMiB: req.DiskMiB, Owner: ownerMark(c.owner)})
	}()
	return sn, nil
}

// ownerMark tells an owner from the others without its name.
func ownerMark(owner string) string {
	h := sha256.Sum256([]byte("import " + owner))
	return hex.EncodeToString(h[:16])
}

// importTimeout is createTimeout after the wait for a turn on the node.
func importTimeout() time.Duration { return createTimeout + proto.ImportWait }

// runImport waits for the node to make sn. A gateway that stops meanwhile leaves
// the record to the reaper of the next one.
func (s *Server) runImport(nc *nodeConn, sn store.Snapshot, req proto.NodeImportRequest) {
	ctx, cancel := context.WithTimeout(s.baseCtx, importTimeout())
	defer cancel()
	var got proto.NodeSnapshot
	key, err := s.keyToSave(ctx, sn)
	if err == nil {
		req.Key = key
		err = nc.do(ctx, http.MethodPost, "/internal/v1/snapshots/"+sn.ID+"/import", req, &got)
	}
	if err == nil && sn.DiskMiB != 0 && got.DiskMiB > sn.DiskMiB { // an older node looks only at the bytes
		s.dropFiles(sn)
		err = &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("disk_mib: the files of the image need a disk of %d MiB, not %d", got.DiskMiB, sn.DiskMiB)}
	}
	if err == nil {
		_, err = s.finishSnapshot(context.WithoutCancel(ctx), sn, got, sn.TemplateID)
		if err != nil {
			s.log.Warn("an imported image was not recorded", "snapshot", sn.ID, "err", err)
		}
		return
	}
	if s.baseCtx.Err() != nil {
		return
	}
	s.log.Warn("import failed", "snapshot", sn.ID, "image", sn.Image, "node", sn.NodeID, "err", err)
	// The record stays to say why, and a new import of that name replaces it.
	sn.State = proto.SnapshotError
	var ae *apiError
	switch err = tooOld(nc, err, "import images"); {
	case errors.As(err, &ae):
		sn.Error = strings.TrimPrefix(ae.msg, "node: ")
	case errors.Is(err, context.DeadlineExceeded):
		sn.Error = "it took too long"
	default:
		sn.Error = "the node could not be reached, or went away"
	}
	if err := s.putSnapshotState(context.WithoutCancel(ctx), sn); err != nil {
		s.log.Error("store snapshot state", "snapshot", sn.ID, "err", err)
	}
}

func (s *Server) handleImportSnapshot(w http.ResponseWriter, r *http.Request) {
	var req proto.ImportSnapshotRequest
	if err := decodeBody(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	sn, err := s.importSnapshot(r.Context(), callerOf(r), req)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, snapshotToProto(sn))
}

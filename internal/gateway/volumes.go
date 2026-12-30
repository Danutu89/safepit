package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Volumes. The record is here and the disk on one node, where the sandboxes that
// use it start. A volume belongs to its sandbox from before the node hears of the
// two until that sandbox is deleted or lost (store.VolumeStore); the node looks
// again by itself whether a VM still has it.

// maxVolumesPerOwner is there for the disk of the nodes, as maxSnapshotsPerOwner.
const maxVolumesPerOwner = 100

// volumeMaking is after how long nobody makes a volume any more.
const volumeMaking = 5 * time.Minute

var volumeID = regexp.MustCompile(`^vol[a-z2-7]{16}$`)

var errNoVolumeNode = &apiError{code: http.StatusNotImplemented, kind: proto.CodeNotSupported, msg: "no node of this server has volumes: they need the Firecracker runtime, and a node as new as this server"}

func errVolumeInUse(v store.Volume) error {
	msg := "the volume " + v.Name + " is in use"
	if v.SandboxID != "" {
		msg += " by the sandbox " + v.SandboxID
	}
	return &apiError{code: http.StatusConflict, kind: proto.CodeVolumeInUse, msg: msg + ": one sandbox at a time can have it, until that is deleted"}
}

func checkVolumeName(name string) error {
	if !snapshotName.MatchString(name) {
		return badBody("name: want 1 to 63 lower case letters, digits, '.', '_' or '-', starting with a letter or a digit")
	}
	if volumeID.MatchString(name) {
		return badBody("name: it looks like the id of a volume")
	}
	return nil
}

func checkVolumeSize(mib int) error {
	if mib < proto.MinVolumeMiB || mib > proto.MaxVolumeMiB {
		return badBody("size_mib must be from %d to %d", proto.MinVolumeMiB, proto.MaxVolumeMiB)
	}
	return nil
}

// mayUseVolume is mayUse for a volume.
func (c caller) mayUseVolume(v store.Volume) bool {
	return v.OwnerID == c.owner && (c.policy == nil || v.APIKeyID == c.keyID) && c.sandboxID == ""
}

// findVolume fetches a volume of c by its id or name.
func (s *Server) findVolume(ctx context.Context, c caller, ref string) (store.Volume, error) {
	missing := &apiError{code: http.StatusNotFound, msg: "volume not found"}
	if ref == "" || !storableText(ref) {
		return store.Volume{}, missing
	}
	v, err := s.cfg.Store.GetVolume(ctx, c.owner, ref)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return store.Volume{}, s.storeErr(err)
	}
	if err != nil || !c.mayUseVolume(v) {
		return store.Volume{}, missing
	}
	return v, nil
}

// readyVolume is findVolume for one that is about to be used or changed.
func (s *Server) readyVolume(ctx context.Context, c caller, ref string) (store.Volume, error) {
	v, err := s.findVolume(ctx, c, ref)
	switch {
	case err != nil:
	case v.State == proto.VolumeCreating:
		err = &apiError{code: http.StatusConflict, msg: "the volume " + v.Name + " is still being made, or that failed: delete it if it stays so"}
	case v.State != proto.VolumeReady:
		err = &apiError{code: http.StatusConflict, msg: "the volume " + v.Name + " is being deleted"}
	case v.SandboxID != "":
		err = errVolumeInUse(v)
	}
	return v, err
}

func volumeToProto(v store.Volume) proto.Volume {
	return proto.Volume{ID: v.ID, Name: v.Name, State: v.State, SizeMiB: v.SizeMiB, NodeID: v.NodeID, SandboxID: v.SandboxID,
		CreatedAt: v.CreatedAt.UTC(), UpdatedAt: v.UpdatedAt.UTC()}
}

// ---- the volumes themselves ----

// createVolume makes a volume on the node with the fewest sandboxes.
func (s *Server) createVolume(ctx context.Context, c caller, req proto.CreateVolumeRequest) (store.Volume, error) {
	if err := checkVolumeName(req.Name); err != nil {
		return store.Volume{}, err
	}
	if err := checkVolumeSize(req.SizeMiB); err != nil {
		return store.Volume{}, err
	}
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return store.Volume{}, err
	}
	nodes = slices.DeleteFunc(nodes, func(n store.Node) bool { return !nodeCan(n, proto.NodeFeatureVolumes) })
	if len(nodes) == 0 {
		return store.Volume{}, errNoVolumeNode
	}
	for i := range nodes {
		nodes[i].Capacity = 0 // a node that is full of sandboxes has room for a disk
	}
	active, err := s.activeByNode(ctx)
	if err != nil {
		return store.Volume{}, err
	}
	n, err := Pick(nodes, active, func(id string) bool { return s.nodeConnected(ctx, id) }, "", time.Now())
	if errors.Is(err, ErrNoCapacity) {
		err = &apiError{code: http.StatusServiceUnavailable, msg: "no node that has volumes is connected and takes new ones"}
	}
	if err != nil {
		return store.Volume{}, err
	}
	nc, err := s.resolveNode(ctx, n.ID)
	if err != nil {
		return store.Volume{}, err
	}
	v := store.Volume{ID: newID("vol"), OwnerID: c.owner, Name: req.Name, APIKeyID: c.keyID, NodeID: n.ID, SizeMiB: req.SizeMiB,
		State: proto.VolumeCreating, CreatedAt: time.Now().UTC()}
	switch err := ownerErr(s.cfg.Store.CreateVolume(ctx, v, maxVolumesPerOwner)); {
	case errors.Is(err, store.ErrConflict):
		return store.Volume{}, &apiError{code: http.StatusConflict, msg: "there is a volume named " + v.Name + " already"}
	case errors.Is(err, store.ErrTooManyVolumes):
		return store.Volume{}, quotaError(fmt.Sprintf("there are %d volumes, the most an owner can have: delete some", maxVolumesPerOwner))
	case err != nil:
		return store.Volume{}, err
	}
	// Without the client from here on: what the node makes needs its record.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancel()
	err = nc.do(ctx, http.MethodPost, "/internal/v1/volumes", proto.NodeVolumeRequest{ID: v.ID, SizeMiB: v.SizeMiB}, nil)
	if err == nil {
		err = s.recorded(func() error {
			return s.cfg.Store.SetVolumeState(ctx, v.ID, proto.VolumeCreating, proto.VolumeReady)
		})
	}
	if err != nil {
		s.discardVolume(ctx, nc, v)
		return store.Volume{}, err
	}
	v.State, v.UpdatedAt = proto.VolumeReady, time.Now().UTC()
	return v, nil
}

// discardVolume drops a volume that could not be made. When its node can't be
// asked, the record stays for a client to delete.
func (s *Server) discardVolume(ctx context.Context, nc *nodeConn, v store.Volume) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	err := nc.do(ctx, http.MethodDelete, "/internal/v1/volumes/"+v.ID, nil, nil)
	if err == nil {
		err = s.cfg.Store.DeleteVolume(ctx, v.ID)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Warn("a volume that failed is still there", "volume", v.ID, "node", v.NodeID, "err", err)
	}
}

// resizeVolume makes a volume bigger. Its record changes first, for the limits of
// the owner. The same size again is no error: the node may not have heard of it.
func (s *Server) resizeVolume(ctx context.Context, c caller, ref string, sizeMiB int) (store.Volume, error) {
	if err := checkVolumeSize(sizeMiB); err != nil {
		return store.Volume{}, err
	}
	v, err := s.readyVolume(ctx, c, ref)
	if err != nil {
		return v, err
	}
	if sizeMiB < v.SizeMiB {
		return v, badBody("size_mib: the volume has %d, and can only get bigger", v.SizeMiB)
	}
	nc, err := s.resolveNode(ctx, v.NodeID)
	if err != nil {
		return v, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteTimeout)
	defer cancel()
	if err := s.volumeErr(v, s.cfg.Store.ResizeVolume(ctx, v.ID, sizeMiB)); err != nil {
		return v, err
	}
	if err := nc.do(ctx, http.MethodPatch, "/internal/v1/volumes/"+v.ID, proto.NodeVolumeRequest{SizeMiB: sizeMiB}, nil); err != nil {
		if nodeDidNothing(err) {
			if rerr := s.cfg.Store.ResizeVolume(ctx, v.ID, v.SizeMiB); rerr != nil {
				s.log.Warn("the record of a volume has a size that its disk doesn't", "volume", v.ID, "err", rerr)
			}
		}
		return v, err
	}
	v.SizeMiB, v.UpdatedAt = sizeMiB, time.Now().UTC()
	return v, nil
}

// volumeErr is what the client gets for an error of the store about v.
func (s *Server) volumeErr(v store.Volume, err error) error {
	switch {
	case errors.Is(err, store.ErrVolumeInUse):
		v.SandboxID = "" // that may be another one by now
		return errVolumeInUse(v)
	case errors.Is(err, store.ErrNotFound):
		return &apiError{code: http.StatusConflict, msg: "the volume " + v.Name + " is being deleted"}
	}
	return ownerErr(err)
}

// deleteVolume deletes a volume and all that is in it. Its record says so first:
// from then on no sandbox gets it.
func (s *Server) deleteVolume(ctx context.Context, c caller, ref string) error {
	v, err := s.findVolume(ctx, c, ref)
	if err != nil {
		return err
	}
	if v.State == proto.VolumeCreating && time.Since(v.CreatedAt) < volumeMaking {
		return &apiError{code: http.StatusConflict, msg: "the volume " + v.Name + " is still being made", retryAfter: 5}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteTimeout)
	defer cancel()
	was := v.State
	if was != proto.VolumeDeleting {
		if err := s.cfg.Store.SetVolumeState(ctx, v.ID, was, proto.VolumeDeleting); errors.Is(err, store.ErrVolumeInUse) {
			return errVolumeInUse(v)
		} else if err != nil {
			return s.volumeErr(v, err)
		}
	}
	nc, err := s.resolveNode(ctx, v.NodeID)
	if err == nil {
		err = nc.do(ctx, http.MethodDelete, "/internal/v1/volumes/"+v.ID, nil, nil)
	} else if _, gone := s.cfg.Store.GetNode(ctx, v.NodeID); errors.Is(gone, store.ErrNotFound) {
		err = nil // the disk went away with its node
	}
	if err != nil {
		if nc == nil || nodeDidNothing(err) {
			// It has all its files, so it can be used again.
			if serr := s.cfg.Store.SetVolumeState(ctx, v.ID, proto.VolumeDeleting, was); serr != nil {
				s.log.Warn("a volume that was not deleted says that it is being deleted", "volume", v.ID, "err", serr)
			}
		}
		return err
	}
	if err := s.recorded(func() error { return s.cfg.Store.DeleteVolume(ctx, v.ID) }); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// ---- in a sandbox ----

// volumesFor returns the volumes that a create asks for, and what its node has to
// know of them.
func (s *Server) volumesFor(ctx context.Context, c caller, asked []proto.VolumeMount) ([]store.Volume, []proto.VolumeMount, error) {
	if len(asked) == 0 {
		return nil, nil, nil
	}
	if len(asked) > proto.MaxSandboxVolumes {
		return nil, nil, badBody("volumes: a sandbox can have %d", proto.MaxSandboxVolumes)
	}
	var vols []store.Volume
	var mounts []proto.VolumeMount
	for i, a := range asked {
		if a.Volume == "" {
			return nil, nil, badBody("volumes[%d].volume is required: the id or the name of one", i)
		}
		if err := proto.CheckVolumePath(a.Path); err != nil || !storableText(a.Path) {
			return nil, nil, badBody("volumes[%d].path: %v", i, err)
		}
		v, err := s.readyVolume(ctx, c, a.Volume)
		if err != nil {
			return nil, nil, err
		}
		vols, mounts = append(vols, v), append(mounts, proto.VolumeMount{Volume: v.ID, Path: a.Path})
	}
	return vols, mounts, nil
}

// withVolumes leaves the nodes that have all of vols. One that was put back to an
// older version, or has another runtime now, would start the sandbox without them.
func withVolumes(vols []store.Volume, nodes []store.Node) ([]store.Node, error) {
	for _, v := range vols {
		if i := slices.IndexFunc(nodes, func(n store.Node) bool { return n.ID == v.NodeID }); i >= 0 && !nodeCan(nodes[i], proto.NodeFeatureVolumes) {
			return nil, &apiError{code: http.StatusConflict, kind: proto.CodeNotSupported, msg: "the node " + v.NodeID + " of the volume " + v.Name + " has no volumes any more: its version or its runtime changed"}
		}
		had := len(nodes) > 0
		nodes = slices.DeleteFunc(slices.Clone(nodes), func(n store.Node) bool { return n.ID != v.NodeID })
		if len(nodes) == 0 && had {
			return nil, &apiError{code: http.StatusConflict, msg: "the volume " + v.Name + " is on the node " + v.NodeID + ", which can't start this sandbox: it needs a node that has all it asks for"}
		}
	}
	return nodes, nil
}

// takeVolumes gives vols to sb, whose record is in the store already: it holds
// them as long as it lives.
func (s *Server) takeVolumes(ctx context.Context, sb store.Sandbox, vols []store.Volume) error {
	for _, v := range vols {
		if err := s.cfg.Store.AcquireVolume(ctx, v.ID, sb.ID); err != nil {
			return s.volumeErr(v, err)
		}
	}
	return nil
}

func encodeVolumes(mounts []proto.VolumeMount) string {
	if len(mounts) == 0 {
		return ""
	}
	b, _ := json.Marshal(mounts) // two strings each
	return string(b)
}

// volumesOf are the volumes of sb, as its record has them.
func volumesOf(sb store.Sandbox) []proto.VolumeMount {
	var out []proto.VolumeMount
	if sb.Volumes == "" || json.Unmarshal([]byte(sb.Volumes), &out) != nil {
		return nil
	}
	return out
}

// refuseVolumes refuses what a sandbox with a volume can't do.
func refuseVolumes(sb store.Sandbox, why string) error {
	if sb.Volumes == "" {
		return nil
	}
	return &apiError{code: http.StatusConflict, kind: proto.CodeNotSupported, msg: why}
}

// ---- HTTP ----

func (s *Server) volumeRoutes() {
	s.mux.Handle("POST /v1/volumes", s.authed(s.idempotent(s.handleCreateVolume)))
	s.mux.Handle("GET /v1/volumes", s.authed(s.handleListVolumes))
	s.mux.Handle("GET /v1/volumes/{id}", s.authed(s.handleGetVolume))
	s.mux.Handle("PATCH /v1/volumes/{id}", s.authed(s.handleResizeVolume))
	s.mux.Handle("DELETE /v1/volumes/{id}", s.authed(s.idempotent(s.handleDeleteVolume)))
}

func (s *Server) handleCreateVolume(w http.ResponseWriter, r *http.Request) {
	var req proto.CreateVolumeRequest
	err := decodeBody(r, &req)
	var v store.Volume
	if err == nil {
		v, err = s.createVolume(r.Context(), callerOf(r), req)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, volumeToProto(v))
}

func (s *Server) handleListVolumes(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	list, err := s.cfg.Store.ListVolumes(r.Context(), c.owner)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	out := make([]proto.Volume, 0, len(list))
	for _, v := range list {
		if c.mayUseVolume(v) {
			out = append(out, volumeToProto(v))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetVolume(w http.ResponseWriter, r *http.Request) {
	v, err := s.findVolume(r.Context(), callerOf(r), r.PathValue("id"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, volumeToProto(v))
}

func (s *Server) handleResizeVolume(w http.ResponseWriter, r *http.Request) {
	var req proto.UpdateVolumeRequest
	err := decodeBody(r, &req)
	var v store.Volume
	if err == nil {
		v, err = s.resizeVolume(r.Context(), callerOf(r), r.PathValue("id"), req.SizeMiB)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, volumeToProto(v))
}

func (s *Server) handleDeleteVolume(w http.ResponseWriter, r *http.Request) {
	if err := s.deleteVolume(r.Context(), callerOf(r), r.PathValue("id")); err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

// Named snapshots. The record is here and the files are on a node, or in the
// store that the nodes share.

// maxSnapshotsPerOwner is there for the disk of the nodes: snapshots outlive
// their sandboxes, and no quota of sandboxes counts them.
const maxSnapshotsPerOwner = 100

var (
	snapshotName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	snapshotID   = regexp.MustCompile(`^snap[a-z2-7]{16}$`)
)

func checkSnapshotName(name string) error {
	if !snapshotName.MatchString(name) {
		return &apiError{code: http.StatusBadRequest, msg: "name: want 1 to 63 lower case letters, digits, '.', '_' or '-', starting with a letter or a digit"}
	}
	if snapshotID.MatchString(name) {
		return &apiError{code: http.StatusBadRequest, msg: "name: it looks like the id of a snapshot"}
	}
	return nil
}

// mayUseSnapshot is mayUse for a snapshot.
func (c caller) mayUseSnapshot(sn store.Snapshot) bool {
	return sn.OwnerID == c.owner && (c.policy == nil || sn.APIKeyID == c.keyID) && c.sandboxID == ""
}

// findSnapshot fetches a snapshot of c by its id or name.
func (s *Server) findSnapshot(ctx context.Context, c caller, ref string) (store.Snapshot, error) {
	missing := &apiError{code: http.StatusNotFound, msg: "snapshot not found"}
	if ref == "" || !storableText(ref) {
		return store.Snapshot{}, missing
	}
	sn, err := s.cfg.Store.GetSnapshot(ctx, c.owner, ref)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return store.Snapshot{}, s.storeErr(err)
	}
	if err != nil || !c.mayUseSnapshot(sn) {
		return store.Snapshot{}, missing
	}
	return sn, nil
}

// readySnapshot is findSnapshot for one that is about to be used.
func (s *Server) readySnapshot(ctx context.Context, c caller, ref string) (store.Snapshot, error) {
	sn, err := s.findSnapshot(ctx, c, ref)
	switch {
	case err != nil:
	case sn.State == proto.SnapshotCreating:
		err = &apiError{code: http.StatusConflict, msg: "the snapshot " + sn.Name + " is still being made", retryAfter: 5}
	case sn.State != proto.SnapshotReady:
		err = &apiError{code: http.StatusConflict, msg: "the snapshot " + sn.Name + " could not be made: " + sn.Error}
	case sn.Shared:
		var key proto.SnapshotKey
		if key, err = s.findSnapshotKey(ctx, store.KeyOfSnapshot, sn.ID); key != nil {
			sn.Key = &key
		}
	}
	return sn, err
}

// snapshotOn reports whether the node n can read the files of sn, and run what
// is in it.
func snapshotOn(sn store.Snapshot, n store.Node) bool {
	if n.ID != sn.NodeID && !(sn.Shared && sharesSnapshots(n)) {
		return false
	}
	if sn.Key != nil && !nodeCan(n, proto.NodeFeatureSealed) {
		return false
	}
	return n.Runtime == sn.Runtime && (sn.RootOnly || n.CPUTemplate == sn.CPUTemplate)
}

// snapshotNode returns a node that has the files of sn: the one that wrote them,
// or another one with the same store. It is nil when they went away with their
// node.
func (s *Server) snapshotNode(ctx context.Context, sn store.Snapshot) (*nodeConn, error) {
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return nil, s.storeErr(err)
	}
	known := false
	slices.SortFunc(nodes, func(a, b store.Node) int { // its own first
		return cmp.Or(-cmp.Compare(btoi(a.ID == sn.NodeID), btoi(b.ID == sn.NodeID)), cmp.Compare(a.ID, b.ID))
	})
	for _, n := range nodes {
		if n.ID != sn.NodeID && !(sn.Shared && sharesSnapshots(n)) || sn.Key != nil && !nodeCan(n, proto.NodeFeatureSealed) {
			continue
		}
		known = true
		if nc, err := s.resolveNode(ctx, n.ID); err == nil {
			return nc, nil
		}
	}
	if known || sn.Shared {
		return nil, &apiError{code: http.StatusServiceUnavailable, msg: "the node with the snapshot, " + sn.NodeID + ", is not connected"}
	}
	return nil, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// tooOld turns the answer of a node that doesn't know a call into what to do
// about it.
func tooOld(nc *nodeConn, err error, what string) error {
	if ae := (*apiError)(nil); errors.As(err, &ae) && ae.code == http.StatusNotFound && strings.Contains(ae.msg, "page not found") {
		return &apiError{code: http.StatusConflict, msg: "node " + nc.id + " is older than this server and can't " + what + ": upgrade it"}
	}
	return err
}

// newSnapshot records a snapshot that is about to be made. One of that name
// which failed makes room for it.
func (s *Server) newSnapshot(ctx context.Context, c caller, sn store.Snapshot) error {
	if err := checkSnapshotName(sn.Name); err != nil {
		return err
	}
	sn.CreatedAt = time.Now().UTC()
	sn.UpdatedAt = sn.CreatedAt
	made := s.snapshotEvent(ctx, proto.EventSnapshotCreated)
	err := s.cfg.Store.CreateSnapshot(ctx, sn, maxSnapshotsPerOwner, made.make(sn))
	if errors.Is(err, store.ErrConflict) {
		old, ferr := s.findSnapshot(ctx, c, sn.Name)
		if ferr != nil || old.State != proto.SnapshotError {
			return &apiError{code: http.StatusConflict, msg: "there is a snapshot named " + sn.Name + " already"}
		}
		if err := s.removeSnapshot(ctx, old); err != nil {
			return err
		}
		err = s.cfg.Store.CreateSnapshot(ctx, sn, maxSnapshotsPerOwner, made.make(sn))
	}
	if err == nil {
		made.tell(ctx)
	}
	if errors.Is(err, store.ErrConflict) {
		return &apiError{code: http.StatusConflict, msg: "there is a snapshot named " + sn.Name + " already"}
	}
	return ownerErr(err)
}

// saveSnapshot makes a named snapshot of sb, which findSandbox returned with its
// node nc. It goes on without the client: what the node wrote needs its record.
func (s *Server) saveSnapshot(ctx context.Context, c caller, sb store.Sandbox, nc *nodeConn, req proto.SaveSnapshotRequest) (store.Snapshot, error) {
	if sb.AgentAuth != "" {
		return store.Snapshot{}, &apiError{code: http.StatusConflict, msg: "a sandbox with agent_auth can't be saved: the snapshot could have its session"}
	}
	if err := refuseWhileRun(sb); err != nil {
		return store.Snapshot{}, err
	}
	if err := s.awake(ctx, c.own, nc, sb); err != nil {
		return store.Snapshot{}, err
	}
	sn := store.Snapshot{
		ID: newID("snap"), OwnerID: c.owner, Name: req.Name, APIKeyID: c.keyID, NodeID: sb.NodeID, Runtime: sb.Runtime,
		TemplateID: sb.TemplateID, RootOnly: req.RootOnly, SourceID: sb.ID, State: proto.SnapshotCreating,
	}
	if err := s.newSnapshot(ctx, c, sn); err != nil {
		return store.Snapshot{}, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancel()
	key, err := s.keyToSave(ctx, sn)
	if err != nil {
		s.discardSnapshot(ctx, sn, errNotAsked)
		return store.Snapshot{}, err
	}
	var got proto.NodeSnapshot
	err = nc.do(ctx, http.MethodPost, "/internal/v1/sandboxes/"+sb.ID+"/save", proto.NodeSaveRequest{SnapshotID: sn.ID, RootOnly: req.RootOnly, Key: key}, &got)
	if err != nil {
		s.discardSnapshot(ctx, sn, err)
		return store.Snapshot{}, tooOld(nc, err, "save snapshots")
	}
	sn, err = s.finishSnapshot(ctx, sn, got, sb.TemplateID)
	if err != nil {
		return store.Snapshot{}, err
	}
	s.usage(ctx, sb, "snapshot")
	return sn, nil
}

// snapshotConfig is what store.Snapshot.Config has.
type snapshotConfig struct {
	Env    map[string]string `json:"env,omitempty"`    // of the image
	Digest string            `json:"digest,omitempty"` // of the image
	// LeastDiskMiB is what the files need, when Snapshot.DiskMiB is a size that
	// somebody chose. Without it, that is both.
	LeastDiskMiB int `json:"least_disk_mib,omitempty"`
}

// snapshotSettings reads store.Snapshot.Config.
func snapshotSettings(sn store.Snapshot) (cfg snapshotConfig, err error) {
	if sn.Config != "" {
		if err = json.Unmarshal([]byte(sn.Config), &cfg); err != nil {
			err = fmt.Errorf("the record of the snapshot %s: %w", sn.ID, err)
		}
	}
	return cfg, err
}

// leastDisk is the smallest disk that the files of sn fit on.
func (cfg snapshotConfig) leastDisk(sn store.Snapshot) int {
	return cmp.Or(cfg.LeastDiskMiB, sn.DiskMiB)
}

// finishSnapshot records what the node wrote. Without a record nobody could use
// it or delete it, so then it goes.
func (s *Server) finishSnapshot(ctx context.Context, sn store.Snapshot, got proto.NodeSnapshot, template string) (store.Snapshot, error) {
	maps.DeleteFunc(got.Env, func(k, v string) bool { return !storableText(k, v) })
	cfg := snapshotConfig{Env: got.Env, Digest: got.Digest}
	if sn.DiskMiB != 0 {
		cfg.LeastDiskMiB = got.DiskMiB
	}
	config, err := json.Marshal(cfg)
	if err != nil {
		return store.Snapshot{}, err
	}
	sn.State, sn.Runtime, sn.CPUTemplate, sn.TemplateID = proto.SnapshotReady, got.Runtime, got.CPUTemplate, template
	if got.Shared { // a node of an owner can't have written to our store, whatever it says
		if n, err := s.cfg.Store.GetNode(ctx, sn.NodeID); err != nil || !sharesSnapshots(n) {
			got.Shared = false
		}
	}
	sn.Shared, sn.RootOnly, sn.SizeBytes, sn.Config = got.Shared, got.RootOnly, min(max(got.SizeBytes, 0), maxStoredBytes), string(config)
	sn.VCPUs, sn.MemoryMiB, sn.DiskMiB = cmp.Or(sn.VCPUs, got.VCPUs), cmp.Or(sn.MemoryMiB, got.MemoryMiB), cmp.Or(sn.DiskMiB, got.DiskMiB)
	if err := s.putSnapshotState(ctx, sn); errors.As(err, new(*store.LimitError)) {
		s.dropFiles(sn) // the record stays, to say why
		return store.Snapshot{}, ownerErr(err)
	} else if err != nil {
		s.discardSnapshot(ctx, sn, errNotRecorded)
		if errors.Is(err, store.ErrNotFound) {
			err = &apiError{code: http.StatusConflict, msg: "the snapshot " + sn.Name + " was deleted while it was made"}
		}
		return store.Snapshot{}, err
	}
	if cur, err := s.cfg.Store.GetSnapshot(ctx, sn.OwnerID, sn.ID); err == nil {
		return cur, nil
	}
	return sn, nil
}

// putSnapshotState is FinishSnapshot with a few more tries, as for sandboxes,
// and tells the webhooks what became of sn.
func (s *Server) putSnapshotState(ctx context.Context, sn store.Snapshot) error {
	done := s.snapshotEvent(ctx, "")
	err := s.cfg.Store.FinishSnapshot(ctx, sn, done.make)
	for _, pause := range recordRetries {
		if err == nil || errors.Is(err, store.ErrNotFound) || errors.As(err, new(*store.LimitError)) {
			break
		}
		time.Sleep(pause)
		err = s.cfg.Store.FinishSnapshot(ctx, sn, done.make)
	}
	if err == nil || errors.As(err, new(*store.LimitError)) {
		done.tell(ctx)
	}
	return err
}

// discardSnapshot drops the record of a snapshot that its node failed to make
// with cause. While the node may have some of its files the record stays, as one
// that failed or, at worst, for the reaper.
func (s *Server) discardSnapshot(ctx context.Context, sn store.Snapshot, cause error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	done, gone := s.snapshotEvent(ctx, ""), s.snapshotEvent(ctx, proto.EventSnapshotDeleted)
	sn.State, sn.Error = proto.SnapshotError, "it could not be saved"
	var err error
	if nodeDidNothing(cause) { // or it cleaned up
		err = s.cfg.Store.DeleteSnapshot(ctx, sn.ID, done.make(sn), gone.make(sn))
	} else if err = s.removeFiles(ctx, sn); err == nil {
		err = s.cfg.Store.DeleteSnapshot(ctx, sn.ID, done.make(sn), gone.make(sn))
	}
	if err == nil {
		done.tell(ctx)
		gone.tell(ctx)
	}
	if err == nil || errors.Is(err, store.ErrNotFound) {
		return
	}
	s.log.WarnContext(ctx, "a snapshot that failed is still there", "snapshot", sn.ID, "node", sn.NodeID, "err", err)
	sn.Error = "it could not be saved; delete it"
	if err := s.cfg.Store.FinishSnapshot(ctx, sn, done.make); err != nil {
		s.log.ErrorContext(ctx, "store snapshot state", "snapshot", sn.ID, "err", err)
		return
	}
	done.tell(ctx)
}

// dropFiles deletes the files of sn, whose record stays. What is left of them
// goes when that is deleted.
func (s *Server) dropFiles(sn store.Snapshot) {
	ctx, cancel := context.WithTimeout(context.Background(), discardTimeout)
	defer cancel()
	if err := s.removeFiles(ctx, sn); err != nil {
		s.log.WarnContext(ctx, "the files of a snapshot over the limit of its owner are still there", "snapshot", sn.ID, "node", sn.NodeID, "err", err)
	}
}

func (s *Server) removeFiles(ctx context.Context, sn store.Snapshot) error {
	nc, err := s.snapshotNode(ctx, sn)
	if err != nil || nc == nil {
		return err
	}
	return nc.do(ctx, http.MethodDelete, "/internal/v1/snapshots?prefix="+url.QueryEscape(snapshot.NamedPrefix(sn.ID)), nil, nil)
}

// removeSnapshot deletes the files of sn and then its record.
func (s *Server) removeSnapshot(ctx context.Context, sn store.Snapshot) error {
	if err := s.removeFiles(ctx, sn); err != nil {
		return err
	}
	gone := s.snapshotEvent(ctx, proto.EventSnapshotDeleted)
	err := s.cfg.Store.DeleteSnapshot(ctx, sn.ID, gone.make(sn))
	if errors.Is(err, store.ErrNotFound) { // another request was faster
		return nil
	}
	if err == nil {
		gone.tell(ctx)
	}
	return err
}

// reapSnapshots clears the snapshots that nobody finishes any more, as abandoned
// does for sandboxes.
func (s *Server) reapSnapshots(ctx context.Context, now time.Time) {
	list, err := s.cfg.Store.ListSnapshots(ctx, "")
	if err != nil {
		s.log.WarnContext(ctx, "reaper: list snapshots failed", "err", err)
		return
	}
	for _, sn := range list {
		limit := createTimeout
		if sn.Image != "" {
			limit = importTimeout()
		}
		if sn.State != proto.SnapshotCreating || now.Sub(sn.CreatedAt) <= limit+createGrace {
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, reaperDestroyTimeout)
		done, gone := s.snapshotEvent(ctx, ""), s.snapshotEvent(ctx, proto.EventSnapshotDeleted)
		sn.State, sn.Error = proto.SnapshotError, "the server stopped while it was made"
		err := s.removeFiles(dctx, sn)
		if err == nil {
			err = s.cfg.Store.DeleteSnapshot(dctx, sn.ID, done.make(sn), gone.make(sn))
		}
		cancel()
		if errors.Is(err, store.ErrNotFound) {
			continue // another replica was faster
		}
		if err != nil {
			s.log.WarnContext(ctx, "reaper: delete abandoned snapshot failed, will retry", "snapshot", sn.ID, "err", err)
			continue
		}
		done.tell(ctx)
		gone.tell(ctx)
		s.log.InfoContext(ctx, "reaper: deleted abandoned snapshot", "snapshot", sn.ID)
	}
}

// fromSnapshot fills req in with what sn has, for a sandbox made of it.
func fromSnapshot(req proto.CreateSandboxRequest, sn store.Snapshot, egress *proto.EgressPolicy) (proto.CreateSandboxRequest, error) {
	bad := func(format string, args ...any) (proto.CreateSandboxRequest, error) {
		return req, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf(format, args...)}
	}
	cfg, err := snapshotSettings(sn)
	if err != nil {
		return req, err
	}
	if sn.RootOnly {
		if least := cfg.leastDisk(sn); req.DiskMiB != 0 && req.DiskMiB < least {
			return bad("disk_mib: the snapshot %s needs %d", sn.Name, least)
		}
		req.VCPUs = cmp.Or(req.VCPUs, sn.VCPUs)
		req.MemoryMiB = cmp.Or(req.MemoryMiB, sn.MemoryMiB)
		if cfg.LeastDiskMiB == 0 {
			req.DiskMiB = cmp.Or(req.DiskMiB, max(sn.DiskMiB, proto.DefaultDiskMiB))
		}
		req.DiskMiB = cmp.Or(req.DiskMiB, sn.DiskMiB)
	} else {
		for _, f := range []struct {
			name      string
			want, has int
		}{{"vcpus", req.VCPUs, sn.VCPUs}, {"memory_mib", req.MemoryMiB, sn.MemoryMiB}, {"disk_mib", req.DiskMiB, sn.DiskMiB}} {
			if f.want != 0 && f.want != f.has {
				return bad("%s: the snapshot %s has the memory of a running sandbox, and so its size: leave it out (%d), or save one with root_only", f.name, sn.Name, f.has)
			}
		}
		req.VCPUs, req.MemoryMiB, req.DiskMiB = sn.VCPUs, sn.MemoryMiB, sn.DiskMiB
	}
	if len(cfg.Env) > 0 {
		env := cfg.Env
		if egress != nil { // see checkEnv
			for _, c := range egress.Credentials {
				for name := range c.Env {
					delete(env, name)
				}
			}
		}
		maps.Copy(env, req.Env)
		req.Env = env
	}
	return req, nil
}

func snapshotToProto(sn store.Snapshot) proto.Snapshot {
	return proto.Snapshot{
		ID: sn.ID, Name: sn.Name, State: sn.State, Error: sn.Error, RootOnly: sn.RootOnly, Template: sn.TemplateID, Runtime: sn.Runtime,
		NodeID: sn.NodeID, Shared: sn.Shared, SandboxID: sn.SourceID, Image: sn.Image,
		VCPUs: sn.VCPUs, MemoryMiB: sn.MemoryMiB, DiskMiB: sn.DiskMiB, SizeBytes: sn.SizeBytes,
		CreatedAt: sn.CreatedAt, UpdatedAt: sn.UpdatedAt,
	}
}

func (s *Server) snapshotRoutes() {
	m := s.mux
	m.Handle("POST /v1/sandboxes/{id}/snapshots", s.authed(s.handleSaveSnapshot))
	m.Handle("POST /v1/sandboxes/{id}/restore", s.authed(s.handleRestore))
	m.Handle("GET /v1/snapshots", s.authed(s.handleListSnapshots))
	m.Handle("POST /v1/snapshots/import", s.authed(s.handleImportSnapshot))
	m.Handle("GET /v1/snapshots/{id}", s.authed(s.handleGetSnapshot))
	m.Handle("DELETE /v1/snapshots/{id}", s.authed(s.handleDeleteSnapshot))
	m.Handle("GET /v1/snapshots/{id}/files", s.authed(s.handleSnapshotFiles))
}

func (s *Server) handleSaveSnapshot(w http.ResponseWriter, r *http.Request) {
	var req proto.SaveSnapshotRequest
	if err := decodeBody(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	sb, nc, err := s.loadSandbox(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	sn, err := s.saveSnapshot(r.Context(), callerOf(r), sb, nc, req)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, snapshotToProto(sn))
}

func (s *Server) handleListSnapshots(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	list, err := s.cfg.Store.ListSnapshots(r.Context(), c.owner)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	out := make([]proto.Snapshot, 0, len(list))
	for _, sn := range list {
		if c.mayUseSnapshot(sn) {
			out = append(out, snapshotToProto(sn))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetSnapshot(w http.ResponseWriter, r *http.Request) {
	sn, err := s.findSnapshot(r.Context(), callerOf(r), r.PathValue("id"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, snapshotToProto(sn))
}

func (s *Server) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	sn, err := s.findSnapshot(r.Context(), callerOf(r), r.PathValue("id"))
	if err == nil && sn.State == proto.SnapshotCreating {
		err = &apiError{code: http.StatusConflict, msg: "the snapshot " + sn.Name + " is still being made", retryAfter: 5}
	}
	if own := callerOf(r).own; err == nil && own != nil && own.DefaultSnapshot == sn.ID {
		err = &apiError{code: http.StatusConflict, kind: proto.CodeDefaultSnapshot, msg: "new sandboxes of this owner start from the snapshot " + sn.Name + ": whoever runs the server has to choose another default first"}
	}
	if err == nil {
		// As for a sandbox: what began is finished without the client.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), deleteTimeout)
		defer cancel()
		err = s.removeSnapshot(ctx, sn)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSnapshotFiles(w http.ResponseWriter, r *http.Request) {
	sn, err := s.readySnapshot(r.Context(), callerOf(r), r.PathValue("id"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	nc, err := s.snapshotNode(r.Context(), sn)
	if err == nil && nc == nil {
		err = &apiError{code: http.StatusConflict, msg: "the files of the snapshot went away with the node " + sn.NodeID}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	files := []proto.FileEntry{}
	path := cmp.Or(r.URL.Query().Get("path"), "/")
	if err := listFiles(r.Context(), nc, sn, path, &files); err != nil {
		s.writeErr(w, r, tooOld(nc, err, "list the files of a snapshot"))
		return
	}
	writeJSON(w, http.StatusOK, files)
}

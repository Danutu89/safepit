package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// Named snapshots. The gateway has their names and owners; a node only knows
// their files, under snapshot.NamedPrefix, which nothing but a request of the
// gateway deletes.

const (
	errNoStore      = publicError("node has no snapshot store")
	errNoSaver      = publicError("the runtime of this node can't save snapshots")
	errSaveWithAuth = conflictError("a sandbox with agent_auth can't be saved or restored: the snapshot could have its session")
	errSnapshotID   = publicError("bad snapshot id")
)

// maxSnapshotFiles is how many files of one directory a listing may have.
const maxSnapshotFiles = 10_000

// syncTimeout is for writing to the disk what the guest has in memory.
const syncTimeout = 30 * time.Second

func (n *Node) snapshotRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/save", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeSaveRequest
		if !readBody(w, r, 1<<10, &req) {
			return
		}
		res, err := n.SaveSnapshot(r.Context(), r.PathValue("id"), req)
		n.reply(w, r, res, err)
	})
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/restore", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeInPlaceRequest
		if !readBody(w, r, 1<<10, &req) {
			return
		}
		s, err := n.RestoreInPlaceAs(r.Context(), r.PathValue("id"), req)
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("POST /internal/v1/sandboxes/{id}/forks", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeForksRequest
		if !readBody(w, r, proto.MaxForks<<20, &req) {
			return
		}
		l, err := n.ForkMany(r.Context(), r.PathValue("id"), req.Forks)
		n.reply(w, r, l, err)
	})
	mux.HandleFunc("POST /internal/v1/snapshots/{id}/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeCreateRequest
		if !readBody(w, r, 2<<20, &req) {
			return
		}
		s, err := n.CreateFromSnapshot(r.Context(), r.PathValue("id"), req)
		n.reply(w, r, s, err)
	})
	mux.HandleFunc("POST /internal/v1/snapshots/{id}/import", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeImportRequest
		if !readBody(w, r, 1<<12, &req) {
			return
		}
		res, err := n.ImportSnapshot(r.Context(), r.PathValue("id"), req)
		n.reply(w, r, res, err)
	})
	files := func(w http.ResponseWriter, r *http.Request, dir string, key proto.SnapshotKey) {
		l, err := n.SnapshotFilesAs(r.Context(), r.PathValue("id"), dir, key)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			writeErr(w, http.StatusNotFound, errors.New("no such directory in the snapshot"))
		case errors.Is(err, runtime.ErrNotDir):
			writeErr(w, http.StatusBadRequest, errors.New("not a directory"))
		case errors.Is(err, runtime.ErrTooManyFiles):
			writeErr(w, http.StatusBadRequest, fmt.Errorf("the directory has more than %d files", maxSnapshotFiles))
		default:
			n.reply(w, r, l, err)
		}
	}
	mux.HandleFunc("GET /internal/v1/snapshots/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		files(w, r, r.URL.Query().Get("path"), nil)
	})
	mux.HandleFunc("POST /internal/v1/snapshots/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		var req proto.SnapshotFilesRequest
		if !readBody(w, r, 64<<10, &req) {
			return
		}
		files(w, r, req.Path, req.Key)
	})
}

func readBody(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, limit)).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return false
	}
	return true
}

const workDirName = "work"

// prepareWork empties the directories for what is only needed while the node
// works on it. Another process that has the state directory keeps them.
func (n *Node) prepareWork() {
	if n.cfg.StateDir == "" || n.records.err != nil {
		return
	}
	n.workDir = filepath.Join(n.cfg.StateDir, workDirName)
	if n.cfg.From != nil {
		// That one still works in its own: see OlderGone.
		n.workDir += "-" + strconv.Itoa(os.Getpid())
	}
	dirs, _ := filepath.Glob(filepath.Join(n.cfg.StateDir, workDirName+"*"))
	for _, dir := range dirs {
		if n.cfg.From != nil && dir != n.workDir {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			n.log.Warn("could not delete what the node before this one worked on", "dir", dir, "err", err)
		}
	}
	if !n.snapshotsShared() {
		return
	}
	// The disk of a fork is a clone of the copy there, where the file system can
	// do that, and nothing goes through the bucket.
	local, err := snapshot.NewDisk(filepath.Join(n.workDir, "forks"))
	if err != nil {
		n.log.Warn("the snapshots for forks go through the shared store", "err", err)
		return
	}
	n.forks = local
}

// saver returns the runtime as a runtime.Saver, if the node can keep snapshots.
func (n *Node) saver() (runtime.Saver, error) {
	if n.cfg.Snapshots == nil {
		return nil, errNoStore
	}
	s, ok := n.cfg.Runtime.(runtime.Saver)
	if !ok {
		return nil, errNoSaver
	}
	return s, nil
}

// namedPrefix is snapshot.NamedPrefix for an id that came in a request.
func namedPrefix(id string) (string, error) {
	if !validRecordID(id) {
		return "", errSnapshotID
	}
	return snapshot.NamedPrefix(id), nil
}

// named reads the manifest of a named snapshot that this node can use, and says
// where the rest of it is.
func (n *Node) named(ctx context.Context, id string, key proto.SnapshotKey) (snapshot.SnapshotStore, *snapshot.Manifest, error) {
	if n.cfg.Snapshots == nil {
		return nil, nil, errNoStore
	}
	prefix, err := namedPrefix(id)
	if err != nil {
		return nil, nil, err
	}
	store, m, err := n.readManifest(ctx, key, prefix)
	if errors.Is(err, snapshot.ErrNotFound) {
		return nil, nil, conflictError("the files of the snapshot are not in the store of this node")
	}
	if err != nil {
		return nil, nil, err
	}
	if name := n.cfg.Runtime.Name(); m.Runtime != name {
		return nil, nil, conflictError(fmt.Sprintf("the snapshot was made with the runtime %q and this node has %q", m.Runtime, name))
	}
	if t := n.cpuTemplate(); !m.RootOnly && m.CPUTemplate != t {
		return nil, nil, conflictError(fmt.Sprintf("the snapshot was made with the cpu_template %q and this node has %q", m.CPUTemplate, t))
	}
	return store, m, nil
}

// SaveSnapshot writes a named snapshot of a sandbox, which goes on as it was. It
// is held only while its files are read, not while they are sent.
func (n *Node) SaveSnapshot(ctx context.Context, id string, req proto.NodeSaveRequest) (*proto.NodeSnapshot, error) {
	if _, err := n.saver(); err != nil {
		return nil, err
	}
	prefix, err := namedPrefix(req.SnapshotID)
	if err != nil {
		return nil, err
	}
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	release := onceUnlock(e)
	defer release()
	if len(e.auth) > 0 {
		return nil, errSaveWithAuth
	}
	if err := n.refuseWhileRun(ctx, e); err != nil {
		return nil, err
	}
	var need int64
	if !req.RootOnly {
		need = e.spec.MemoryBytes()
	}
	if err := n.diskRoomFor("a snapshot", need); err != nil {
		return nil, err
	}
	store, err := n.storeToWrite(req.Key, prefix)
	if err != nil {
		return nil, err
	}
	spec := e.spec
	m, err := n.save(ctx, e, store, prefix, runtime.SaveOptions{RootOnly: req.RootOnly}, release)
	if err != nil {
		return nil, err
	}
	return n.saved(ctx, m, spec, prefix)
}

// save writes a snapshot of e in store, and calls release as soon as e is needed
// no more. On failure nothing is left there. Caller holds e.op.
func (n *Node) save(ctx context.Context, e *entry, store snapshot.SnapshotStore, prefix string, opt runtime.SaveOptions, release func()) (*snapshot.Manifest, error) {
	byUser := e.pausedBy == proto.PausedByUser
	if byUser {
		e.copying = true
	}
	if err := n.ensureRunning(ctx, e); err != nil {
		if byUser {
			e.copying = false
		}
		return nil, err
	}
	e.touch()
	if !opt.ForFork {
		n.syncDisk(ctx, e)
	}
	opt.Done = sync.OnceFunc(func() {
		// Firecracker resets the guest's vsock connections when it takes a
		// snapshot: the next request needs a new one.
		e.guestRT.CloseIdleConnections()
		if byUser {
			n.pauseAgain(ctx, e)
			e.copying = false
		}
		release()
	})
	defer opt.Done()
	m, err := n.cfg.Runtime.(runtime.Saver).Save(ctx, e.vm(), store, prefix, opt)
	if err != nil {
		n.cleanupPrefix(store, prefix)
		return nil, err
	}
	return m, nil
}

// syncDisk has a guest with a disk of its own write to it what it only has in
// memory: without the memory, or to list the files, that would be missing. The
// journal makes the disk whole either way.
func (n *Node) syncDisk(ctx context.Context, e *entry) {
	if _, ok := n.cfg.Runtime.(runtime.Trimmer); !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	res, err := e.guestCli.Exec(ctx, proto.ExecRequest{Cmd: []string{"/bin/sync"}, Cwd: "/", TimeoutMs: int(syncTimeout.Milliseconds())})
	if err == nil && res.ExitCode != 0 {
		err = errors.New(brief(cmp.Or(res.Stderr, res.Error)))
	}
	if err != nil {
		n.log.WarnContext(ctx, "the last writes of a sandbox may not be in its snapshot", "sandbox", e.id, "err", err)
	}
}

// saved is what the gateway keeps about a snapshot that spec's sandbox gave.
func (n *Node) saved(ctx context.Context, m *snapshot.Manifest, spec runtime.Spec, prefix string) (*proto.NodeSnapshot, error) {
	size, err := snapshot.StoredSize(ctx, n.cfg.Snapshots, prefix)
	if err != nil {
		n.cleanupPrefix(n.cfg.Snapshots, prefix)
		return nil, err
	}
	res := &proto.NodeSnapshot{
		Runtime: m.Runtime, CPUTemplate: m.CPUTemplate, Template: m.Template, Shared: n.snapshotsShared(), RootOnly: m.RootOnly,
		VCPUs:     cmp.Or(m.VCPUs, spec.VCPUs, proto.DefaultVCPUs),
		MemoryMiB: cmp.Or(m.MemoryMiB, spec.MemoryMiB, proto.DefaultMemoryMiB),
		DiskMiB:   cmp.Or(m.DiskMiB, spec.DiskMiB, proto.DefaultDiskMiB),
		SizeBytes: size,
	}
	if m.RootOnly {
		res.CPUTemplate = "" // any node can boot from the files
	}
	return res, nil
}

// CreateFromSnapshot is Create with the files of a named snapshot, and its
// memory if it has any: then the sandbox has the size of the one it was made of.
func (n *Node) CreateFromSnapshot(ctx context.Context, snap string, req proto.NodeCreateRequest) (*proto.NodeSandbox, error) {
	if req.ID == "" {
		return nil, publicError("id is required")
	}
	if len(req.Auth) > 0 {
		return nil, errSaveWithAuth
	}
	store, m, err := n.named(ctx, snap, req.Key)
	if err != nil {
		return nil, err
	}
	spec := runtime.Spec{Template: m.Template, Env: req.Env, VCPUs: m.VCPUs, MemoryMiB: m.MemoryMiB, DiskMiB: m.DiskMiB}
	if m.RootOnly {
		spec.VCPUs, spec.MemoryMiB, spec.DiskMiB = req.VCPUs, req.MemoryMiB, max(req.DiskMiB, m.DiskMiB)
	}
	e, err := n.reserve(req.ID, req.Egress, spec.VCPUs, spec.MemoryMiB)
	if err != nil {
		return nil, err
	}
	e.idle = req.IdleLimits
	defer e.op.Unlock()
	defer n.free(e)
	if err := n.startFrom(ctx, e, spec, store, m); err != nil {
		return nil, err
	}
	n.startBurst(ctx, e, req.BurstVCPUs)
	if err := n.startRun(ctx, e, req.Run); err != nil {
		n.abandon(ctx, e)
		return nil, err
	}
	return n.started(ctx, e)
}

// startFrom starts e from a snapshot, with what is in spec besides its names. On
// failure e has ended. Caller holds e.op.
func (n *Node) startFrom(ctx context.Context, e *entry, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) error {
	if err := n.startProxy(e); err != nil {
		n.end(e)
		return err
	}
	spec.ID, spec.Name, spec.EgressAddr = e.id, "", e.egressAddr
	spec.Env = withPolicyEnv(maps.Clone(spec.Env), e.policy)
	spec.NoTemplate = spec.NoTemplate || m.NoTemplate
	e.spec = spec
	if m.RootOnly && interceptEnabled(e.policy) {
		spec.CACert = e.proxy.CACertPEM()
	}
	inst, err := n.cfg.Runtime.Restore(ctx, spec, store, m)
	if err != nil {
		n.abandon(ctx, e)
		return err
	}
	switch {
	case !m.RootOnly:
		n.tellGuest(ctx, e)
	case inst != nil && inst.GuestTold:
		n.guestTold(e, nil)
	default: // it boots, as after Create
		if err := n.pushGuestEnv(ctx, e, firstCallTimeout); err != nil {
			n.abandon(ctx, e)
			return fmt.Errorf("node: guest env: %w", err)
		}
		n.guestTold(e, n.writeCACert(ctx, e))
	}
	if m.RootOnly { // it boots; tellGuest did it for the others
		if err := n.writePlaceholders(ctx, e, firstCallTimeout); err != nil {
			n.abandon(ctx, e)
			return err
		}
	}
	return nil
}

// SnapshotFiles lists a directory of a named snapshot.
func (n *Node) SnapshotFiles(ctx context.Context, snap, dir string) ([]proto.FileEntry, error) {
	return n.SnapshotFilesAs(ctx, snap, dir, nil)
}

// SnapshotFilesAs is SnapshotFiles for a snapshot that may be sealed.
func (n *Node) SnapshotFilesAs(ctx context.Context, snap, dir string, key proto.SnapshotKey) ([]proto.FileEntry, error) {
	s, err := n.saver()
	if err != nil {
		return nil, err
	}
	store, m, err := n.named(ctx, snap, key)
	if err != nil {
		return nil, err
	}
	l, err := s.SnapshotFiles(ctx, store, m, path.Clean("/"+dir), maxSnapshotFiles)
	if l == nil {
		l = []proto.FileEntry{}
	}
	return l, err
}

// cleanupPrefix is cleanupSnapshotPrefix for a store that may be another one.
func (n *Node) cleanupPrefix(store snapshot.SnapshotStore, prefix string) {
	if store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := n.deletePrefix(ctx, store, prefix); err != nil {
		n.log.WarnContext(ctx, "snapshot cleanup failed", "prefix", prefix, "err", err)
	}
}

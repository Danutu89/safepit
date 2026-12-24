package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// The host under the nodes of sequence_test.go: VMs that keep their files
// apart, and a snapshot store on disk. Every step of either goes through
// seqHost.at, where a sequence injects its failures.

var (
	errInjected = errors.New("injected failure")
	errDead     = errors.New("the node's process is gone")
)

// seqHost is one life of a node's process and what runs under it.
type seqHost struct {
	// at is asked before each step; a non-nil error is the step's result.
	// after says that the step is done all the same.
	at func(ctx context.Context, step, id string) (after bool, err error)

	mu    sync.Mutex
	vms   map[string]*seqVM
	lns   map[string]*memListener
	busy  map[string]string // the runtime operation running on each sandbox
	wrong []string          // what the node must never ask of a runtime

	ledger *seqLedger // the same one in every life

	inFlight func(id string) int // what a guest says that it is serving; may be nil
}

// seqLedger knows every file ever written in a sandbox. A sandbox is one here
// from its creation, restore from a fork included, until it is destroyed: the
// same id may be used again for another.
type seqLedger struct {
	mu    sync.Mutex
	files []map[string]bool
}

func (l *seqLedger) born(files map[string]bool) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if files = maps.Clone(files); files == nil {
		files = map[string]bool{}
	}
	l.files = append(l.files, files)
	return len(l.files) - 1
}

func (l *seqLedger) wrote(vm int, file string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.files[vm][file] = true
}

// has says whether files is all that was ever written in the sandbox.
func (l *seqLedger) has(vm int, files map[string]bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if want := l.files[vm]; !maps.Equal(want, files) {
		return fmt.Errorf("it has %v, %v was written in it", slices.Sorted(maps.Keys(files)), slices.Sorted(maps.Keys(want)))
	}
	return nil
}

func newSeqHost() *seqHost {
	return &seqHost{vms: map[string]*seqVM{}, lns: map[string]*memListener{}, busy: map[string]string{}, ledger: &seqLedger{}}
}

func (h *seqHost) violation(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wrong = append(h.wrong, fmt.Sprintf(format, args...))
}

func (h *seqHost) vm(id string) *seqVM {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.vms[id]
}

func (h *seqHost) liveIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Sorted(maps.Keys(h.vms))
}

// openListeners names the sandboxes whose proxy still listens.
func (h *seqHost) openListeners() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for id, ln := range h.lns {
		if !ln.isClosed() {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// op marks a runtime operation on id for its duration: the node promises that
// there is only one at a time.
func (h *seqHost) op(id, name string) func() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if other := h.busy[id]; other != "" {
		h.wrong = append(h.wrong, fmt.Sprintf("%s of %s during its %s", name, id, other))
		return func() {}
	}
	h.busy[id] = name
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.busy, id)
	}
}

// seqVM is a guest: files, and what the node told it.
type seqVM struct {
	id string
	n  int // in the ledger
	ln *memListener
	hs *http.Server

	mu     sync.Mutex
	files  map[string]bool
	env    map[string]string
	ca     string
	paused chan struct{} // closed by Resume; nil while it runs
	gone   chan struct{}
}

// vmImage is a VM in a snapshot.
type vmImage struct {
	N     int // in the ledger
	Files map[string]bool
	Env   map[string]string
	CA    string
}

type seqRuntime struct{ h *seqHost }

var _ runtime.EgressBinder = seqRuntime{}

func (r seqRuntime) Name() string { return "seqfake" }

func (r seqRuntime) EgressListen(id string) (net.Listener, error) {
	if _, err := r.h.at(context.Background(), "listen", id); err != nil {
		return nil, err
	}
	ln := newMemListener("/seq/" + id)
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	if old := r.h.lns[id]; old != nil && !old.isClosed() {
		r.h.wrong = append(r.h.wrong, "a second proxy listener for "+id)
	}
	r.h.lns[id] = ln
	return ln, nil
}

func (r seqRuntime) boot(id string, img vmImage) (*runtime.Instance, error) {
	vm := &seqVM{id: id, n: img.N, ln: newMemListener("guest"), files: maps.Clone(img.Files), env: maps.Clone(img.Env), ca: img.CA, gone: make(chan struct{})}
	if vm.files == nil {
		vm.files = map[string]bool{}
	}
	vm.hs = &http.Server{Handler: r.h.guest(vm)}
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	if r.h.vms[id] != nil {
		r.h.wrong = append(r.h.wrong, "a second VM for "+id)
		return nil, errors.New("exists")
	}
	r.h.vms[id] = vm
	go vm.hs.Serve(vm.ln)
	return &runtime.Instance{ID: id, Runtime: r.Name()}, nil
}

func (r seqRuntime) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	defer r.h.op(spec.ID, "create")()
	after, err := r.h.at(ctx, "create", spec.ID)
	if err != nil && !after {
		return nil, err
	}
	return r.booted(spec.ID, vmImage{N: r.h.ledger.born(nil), Env: spec.Env}, err)
}

func (r seqRuntime) Restore(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	defer r.h.op(spec.ID, "restore")()
	rc, err := store.Get(ctx, m.Parts["mem"])
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var img vmImage
	if err := json.NewDecoder(rc).Decode(&img); err != nil {
		r.h.violation("a half-written snapshot was restored for %s: %v", spec.ID, err)
		return nil, err
	}
	after, err := r.h.at(ctx, "restore", spec.ID)
	if err != nil && !after {
		return nil, err
	}
	if m.SandboxID != spec.ID || strings.Contains(m.Parts["mem"], "/fork/") {
		img.N = r.h.ledger.born(img.Files)
	} else if err := r.h.ledger.has(img.N, img.Files); err != nil {
		r.h.violation("%s goes back in time: %v", spec.ID, err)
	}
	return r.booted(spec.ID, img, err)
}

// booted boots a VM. With an error, it is a start that failed and whose
// cleanup failed too: the VM is there until Destroy.
func (r seqRuntime) booted(id string, img vmImage, failed error) (*runtime.Instance, error) {
	in, err := r.boot(id, img)
	if err = errors.Join(failed, err); err != nil {
		return nil, err
	}
	return in, nil
}

func (r seqRuntime) Pause(ctx context.Context, id string) error {
	defer r.h.op(id, "pause")()
	vm := r.h.vm(id)
	if vm == nil {
		return runtime.ErrNotFound
	}
	if _, err := r.h.at(ctx, "pause", id); err != nil {
		return err
	}
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if vm.paused != nil {
		r.h.violation("%s paused twice", id)
		return nil
	}
	vm.paused = make(chan struct{})
	return nil
}

func (r seqRuntime) Resume(ctx context.Context, id string) error {
	defer r.h.op(id, "resume")()
	vm := r.h.vm(id)
	if vm == nil {
		return runtime.ErrNotFound
	}
	if _, err := r.h.at(ctx, "resume", id); err != nil {
		return err
	}
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if vm.paused == nil {
		r.h.violation("%s resumed while it runs", id)
		return nil
	}
	close(vm.paused)
	vm.paused = nil
	return nil
}

func (r seqRuntime) Snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	defer r.h.op(id, "snapshot")()
	vm := r.h.vm(id)
	if vm == nil {
		return nil, runtime.ErrNotFound
	}
	if _, err := r.h.at(ctx, "snapshot", id); err != nil {
		return nil, err
	}
	vm.mu.Lock()
	b, err := json.Marshal(vmImage{vm.n, vm.files, vm.env, vm.ca})
	vm.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if _, err := store.Put(ctx, prefix+"mem.bin", strings.NewReader(string(b))); err != nil {
		return nil, err
	}
	m := &snapshot.Manifest{SandboxID: id, Runtime: r.Name(), Parts: map[string]string{"mem": prefix + "mem.bin"}}
	return m, snapshot.PutManifest(ctx, store, prefix, m)
}

func (r seqRuntime) Destroy(ctx context.Context, id string) error {
	defer r.h.op(id, "destroy")()
	after, err := r.h.at(ctx, "destroy", id)
	if err != nil && !after {
		return err
	}
	r.h.mu.Lock()
	vm := r.h.vms[id]
	delete(r.h.vms, id)
	r.h.mu.Unlock()
	if vm == nil {
		return runtime.ErrNotFound
	}
	close(vm.gone)
	vm.hs.Close()
	return err
}

func (r seqRuntime) Close() error {
	for _, id := range r.h.liveIDs() {
		r.h.mu.Lock()
		vm := r.h.vms[id]
		delete(r.h.vms, id)
		r.h.mu.Unlock()
		if vm != nil {
			close(vm.gone)
			vm.hs.Close()
		}
	}
	return nil
}

func (r seqRuntime) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	vm := r.h.vm(id)
	if vm == nil {
		return nil, runtime.ErrNotFound
	}
	vm.mu.Lock()
	paused := vm.paused != nil
	vm.mu.Unlock()
	if paused {
		return nil, runtime.ErrPaused
	}
	return vm.ln.dial(ctx)
}

// guest answers the part of the agent's API that the node and a sequence use.
// A paused VM answers when it is resumed, or never.
func (h *seqHost) guest(vm *seqVM) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		after, err := h.at(r.Context(), "guest "+r.URL.Path, vm.id)
		vm.mu.Lock()
		for vm.paused != nil {
			resumed := vm.paused
			vm.mu.Unlock()
			select {
			case <-resumed:
			case <-vm.gone:
				return
			case <-r.Context().Done():
				return
			}
			vm.mu.Lock()
		}
		defer vm.mu.Unlock()
		select {
		case <-vm.gone:
			return
		default:
		}
		if err != nil && !after {
			http.Error(w, `{"error":"injected"}`, http.StatusInternalServerError)
			return
		}
		var out any = struct{}{}
		switch r.Method + " " + r.URL.Path {
		case "PUT /v1/env":
			var req struct{ Env map[string]string }
			if json.Unmarshal(body, &req) == nil {
				if vm.env == nil {
					vm.env = map[string]string{}
				}
				maps.Copy(vm.env, req.Env) // it adds, like the real one
			}
		case "PUT /v1/ca":
			vm.ca = string(body)
		case "PUT /v1/files":
			f := path.Base(r.URL.Query().Get("path"))
			if !strings.HasSuffix(f, "-"+vm.id) {
				h.violation("%s was written in %s", f, vm.id)
			}
			vm.files[f] = true
			h.ledger.wrote(vm.n, f)
		case "GET /v1/files/list":
			list := []proto.FileEntry{}
			for _, f := range slices.Sorted(maps.Keys(vm.files)) {
				list = append(list, proto.FileEntry{Name: f})
			}
			out = list
		case "GET /v1/status":
			if h.inFlight != nil {
				out = proto.GuestStatus{InFlight: h.inFlight(vm.id)}
			}
		case "POST /v1/system/sync":
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, `{"error":"injected"}`, http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
}

// seqStore is the disk store with a failure point in front of each call.
type seqStore struct {
	*snapshot.Disk
	h *seqHost
}

func keyID(key string) string {
	_, rest, _ := strings.Cut(key, "/")
	id, _, _ := strings.Cut(rest, "/")
	return id
}

func (s seqStore) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	after, err := s.h.at(ctx, "put", keyID(key))
	if err != nil && !after {
		return 0, err
	}
	n, perr := s.Disk.Put(ctx, key, r)
	return n, errors.Join(err, perr)
}

func (s seqStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if _, err := s.h.at(ctx, "get", keyID(key)); err != nil {
		return nil, err
	}
	return s.Disk.Get(ctx, key)
}

func (s seqStore) Delete(ctx context.Context, key string) error {
	if _, err := s.h.at(ctx, "delete", keyID(key)); err != nil {
		return err
	}
	return s.Disk.Delete(ctx, key)
}

func (s seqStore) List(ctx context.Context, prefix string) ([]snapshot.Info, error) {
	if _, err := s.h.at(ctx, "list", keyID(prefix)); err != nil {
		return nil, err
	}
	return s.Disk.List(ctx, prefix)
}

func (s seqStore) Sync(ctx context.Context, keys []string) error {
	if _, err := s.h.at(ctx, "sync", keyID(keys[0])); err != nil {
		return err
	}
	return s.Disk.Sync(ctx, keys)
}

func (s seqStore) RemoveTree(dir string) error {
	if _, err := s.h.at(context.Background(), "removetree", keyID(dir)); err != nil {
		return err
	}
	return s.Disk.RemoveTree(dir)
}

// memListener is a listener without sockets, so that a sequence leaves nothing
// behind on the host and costs little.
type memListener struct {
	name   string
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newMemListener(name string) *memListener {
	return &memListener{name: name, conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *memListener) isClosed() bool {
	select {
	case <-l.closed:
		return true
	default:
		return false
	}
}

func (l *memListener) Addr() net.Addr { return &net.UnixAddr{Name: l.name, Net: "unix"} }

func (l *memListener) dial(ctx context.Context) (net.Conn, error) {
	a, b := net.Pipe()
	select {
	case l.conns <- b:
		return a, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

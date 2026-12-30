//go:build linux

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// volRuntime is resizeRuntime with volumes. Each is a directory; to mount it a
// guest gets a link to it. It notes what would destroy a real file system: two
// guests that have one volume mounted.
type volRuntime struct {
	*resizeRuntime
	base string

	vmu     sync.Mutex
	links   map[string][]string // volume -> VMs
	mounted map[string]string   // volume -> VM
	log     []string
	fail    func(vm, what string) string // an error of the guest
	twice   []string
}

func newVolRuntime(t *testing.T) *volRuntime {
	r := &volRuntime{resizeRuntime: newResizeRuntime(t), base: t.TempDir(), links: map[string][]string{}, mounted: map[string]string{}}
	return r
}

func (r *volRuntime) CreateVolume(_ context.Context, id string, _ int) error {
	return os.Mkdir(filepath.Join(r.base, id), 0o755)
}

func (r *volRuntime) GrowVolume(id string, _ int) error { return r.free(id) }

func (r *volRuntime) free(id string) error {
	r.vmu.Lock()
	defer r.vmu.Unlock()
	if len(r.links[id]) > 0 {
		return runtime.ErrVolumeInUse
	}
	return nil
}

func (r *volRuntime) DeleteVolume(id string) error {
	if err := r.free(id); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(r.base, id))
}

func (r *volRuntime) attach(spec runtime.Spec) error {
	r.vmu.Lock()
	defer r.vmu.Unlock()
	for _, v := range spec.Volumes {
		if _, err := os.Stat(filepath.Join(r.base, v.ID)); err != nil {
			return runtime.ErrNoVolume
		}
		has := r.links[v.ID]
		if spec.VolumesFrom == "" && len(has) > 0 || spec.VolumesFrom != "" && !slices.Equal(has, []string{spec.VolumesFrom}) {
			return runtime.ErrVolumeInUse
		}
		r.links[v.ID] = append(has, spec.ID)
	}
	return nil
}

func (r *volRuntime) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	if err := r.attach(spec); err != nil {
		return nil, err
	}
	return r.start(spec, func() (*runtime.Instance, error) { return r.resizeRuntime.Create(ctx, spec) })
}

func (r *volRuntime) StartFrom(ctx context.Context, id string, spec runtime.Spec) (*runtime.Instance, error) {
	if err := r.attach(spec); err != nil {
		return nil, err
	}
	return r.start(spec, func() (*runtime.Instance, error) { return r.resizeRuntime.StartFrom(ctx, id, spec) })
}

// start starts a guest whose agent has volumes.
func (r *volRuntime) start(spec runtime.Spec, do func() (*runtime.Instance, error)) (*runtime.Instance, error) {
	r.wrap = func(h http.Handler) http.Handler { return r.agent(spec, r.guest(h)) }
	in, err := do()
	if err != nil {
		r.drop(spec.ID)
	}
	return in, err
}

func (r *volRuntime) agent(spec runtime.Spec, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		what, ok := strings.CutPrefix(req.URL.Path, "/v1/system/volume/")
		if req.URL.Path == "/v1/env" {
			r.note(spec.ID + " env")
		}
		if !ok {
			h.ServeHTTP(w, req)
			return
		}
		var body proto.GuestVolumeRequest
		_ = json.NewDecoder(req.Body).Decode(&body)
		r.note(spec.ID + " " + what)
		if r.fail != nil {
			switch msg := r.fail(spec.ID, what); msg {
			case "":
			case "404":
				http.NotFound(w, req)
				return
			default:
				writeErr(w, http.StatusInternalServerError, errors.New(msg))
				return
			}
		}
		id, at := spec.Volumes[0].ID, filepath.Join(r.root(spec.ID), body.Path)
		r.vmu.Lock()
		defer r.vmu.Unlock()
		switch has := r.mounted[id]; what {
		case "mount":
			if has != "" && has != spec.ID {
				r.twice = append(r.twice, has+" and "+spec.ID)
			}
			if has != spec.ID {
				_ = os.MkdirAll(filepath.Dir(at), 0o755)
				_ = os.RemoveAll(at)
				if err := os.Symlink(filepath.Join(r.base, id), at); err != nil {
					writeErr(w, http.StatusInternalServerError, err)
					return
				}
			}
			r.mounted[id] = spec.ID
		case "unmount":
			if has == spec.ID {
				_ = os.Remove(at)
				delete(r.mounted, id)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func (r *volRuntime) note(s string) {
	r.vmu.Lock()
	defer r.vmu.Unlock()
	r.log = append(r.log, s)
}

func (r *volRuntime) taken() []string {
	r.vmu.Lock()
	defer r.vmu.Unlock()
	out := r.log
	r.log = nil
	return out
}

func (r *volRuntime) drop(vm string) {
	r.vmu.Lock()
	defer r.vmu.Unlock()
	for id, has := range r.links {
		r.links[id] = slices.DeleteFunc(slices.Clone(has), func(s string) bool { return s == vm })
		if r.mounted[id] == vm {
			delete(r.mounted, id)
		}
	}
}

func (r *volRuntime) Destroy(ctx context.Context, id string) error {
	r.note(id + " destroyed")
	if err := r.resizeRuntime.Destroy(ctx, id); err != nil {
		return err
	}
	r.drop(id)
	return nil
}

func (r *volRuntime) check(t *testing.T) {
	t.Helper()
	r.vmu.Lock()
	defer r.vmu.Unlock()
	if len(r.twice) > 0 {
		t.Fatalf("two guests had the volume mounted: %v", r.twice)
	}
}

// newVolNode is a node with sandbox sb1, which has the volume vol1 at /data with a
// file in it.
func newVolNode(t *testing.T, cfg Config) (*Node, *volRuntime) {
	t.Helper()
	bin := t.TempDir()
	df := "#!/bin/sh\necho 'Filesystem 1024-blocks Used Available Capacity Mounted on'\necho /dev/root 9999999 1024 1 1% /\n"
	if err := os.WriteFile(filepath.Join(bin, "df"), []byte(df), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	rt := newVolRuntime(t)
	cfg.Runtime = rt
	n, _ := newRebuildNode(t, cfg)
	if err := n.CreateVolume(t.Context(), proto.NodeVolumeRequest{ID: "vol1", SizeMiB: 64}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Create(t.Context(), withVol("sb1")); err != nil {
		t.Fatal(err)
	}
	put(t, rt.root("sb1"), "data/index.html", "kept", 0o644)
	return n, rt
}

func withVol(id string) proto.NodeCreateRequest {
	return proto.NodeCreateRequest{ID: id, VCPUs: 1, MemoryMiB: 512, Volumes: []proto.VolumeMount{{Volume: "vol1", Path: "/data"}}}
}

func (r *volRuntime) file(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.base, "vol1", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	var ce *codedError
	if !errors.As(err, &ce) || ce.code != code {
		t.Fatalf("%s: got %v, want %s", what, err, code)
	}
}

func TestVolumeOutlivesItsSandbox(t *testing.T) {
	n, rt := newVolNode(t, Config{})
	if got := rt.taken(); !slices.Equal(got, []string{"sb1 mount", "sb1 env"}) {
		t.Fatalf("the services start with the environment, and have to find the volume: %v", got)
	}
	_, err := n.Create(t.Context(), withVol("sb2"))
	wantCode(t, "a second sandbox", err, proto.CodeVolumeInUse)
	if _, ok := n.get("sb2"); ok {
		t.Fatal("sb2 is there")
	}
	wantCode(t, "delete", n.DeleteVolume("vol1"), proto.CodeVolumeInUse)
	wantCode(t, "grow", n.GrowVolume("vol1", 128), proto.CodeVolumeInUse)
	rt.taken()
	if err := n.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := rt.taken(); !slices.Equal(got, []string{"sb1 sync", "sb1 destroyed"}) {
		t.Fatalf("%v", got)
	}
	if rt.file(t) != "kept" {
		t.Fatal("the file is gone")
	}
	if _, err := n.Create(t.Context(), withVol("sb2")); err != nil {
		t.Fatal(err)
	}
	if got := text(rt.root("sb2"), "data/index.html"); got != "kept" {
		t.Fatalf("the next sandbox reads %q", got)
	}
	rt.check(t)
}

func TestVolumeThatCantBeMounted(t *testing.T) {
	n, rt := newVolNode(t, Config{})
	if err := n.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	for msg, want := range map[string]string{"404": "too old for volumes", "bad superblock": "could not be mounted: bad superblock"} {
		rt.fail = func(string, string) string { return msg }
		if _, err := n.Create(t.Context(), withVol("sb2")); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", msg, err)
		}
		if got := rt.ids(); len(got) != 0 {
			t.Fatalf("%s: left %v", msg, got)
		}
	}
	rt.fail = nil
	bad := withVol("sb3")
	bad.Volumes[0].Volume = "gone"
	if _, err := n.Create(t.Context(), bad); err == nil || !strings.Contains(err.Error(), "not on this node") {
		t.Fatalf("a volume that isn't here: %v", err)
	}
	for _, m := range []proto.VolumeMount{{Volume: "../x", Path: "/data"}, {Volume: "vol1", Path: "/etc"}, {Volume: "vol1"}} {
		bad.Volumes = []proto.VolumeMount{m}
		if _, err := n.Create(t.Context(), bad); err == nil {
			t.Errorf("%+v is accepted", m)
		}
	}
	bad.Volumes = []proto.VolumeMount{{Volume: "vol1", Path: "/a"}, {Volume: "vol1", Path: "/b"}}
	if _, err := n.Create(t.Context(), bad); err == nil {
		t.Error("two volumes are accepted")
	}
	if _, err := n.Create(t.Context(), withVol("sb3")); err != nil {
		t.Fatalf("and after all that: %v", err)
	}
}

func TestRebuildAndRestartKeepTheVolume(t *testing.T) {
	n, rt := newVolNode(t, Config{})
	put(t, rt.root("sb1"), "home/dev/f", "home", 0o644)
	run := func(kind string) *proto.Rebuild {
		t.Helper()
		rt.taken()
		var err error
		if kind == "rebuild" {
			_, err = n.Rebuild("sb1", proto.RebuildRequest{Keep: []string{"/data", "/data/x"}})
		} else {
			_, err = n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 256, Restart: true})
		}
		if err != nil {
			t.Fatal(err)
		}
		return awaitRebuild(t, n, "sb1")
	}
	vm := "sb1"
	for _, kind := range []string{"rebuild", "resize", "rebuild"} {
		old := vm
		vm = otherVM("sb1", old)
		if r := run(kind); r.State != proto.RebuildDone {
			t.Fatalf("%s: %+v", kind, r)
		}
		want := []string{old + " sync", old + " unmount", vm + " mount", vm + " env", old + " destroyed"}
		if got := rt.taken(); !slices.Equal(got, want) {
			t.Fatalf("%s: %v, want %v", kind, got, want)
		}
		if a, b := text(rt.root(vm), "data/index.html"), text(rt.root(vm), "home/dev/f"); a != "kept" || b != "home" {
			t.Fatalf("%s: %q, %q", kind, a, b)
		}
		rt.check(t)
	}

	// At each step, what fails leaves the old one with the volume and its services.
	for _, kind := range []string{"rebuild", "resize"} {
		for _, step := range []string{"unmount", "mount"} {
			broke := false
			rt.fail = func(id, what string) string {
				if what == step && !broke && (step == "unmount") == (id == vm) {
					broke = true
					return "busy"
				}
				return ""
			}
			if r := run(kind); r.State != proto.RebuildFailed || !strings.Contains(r.Error, "busy") {
				t.Fatalf("%s, %s: %+v", kind, step, r)
			}
			if got := rt.ids(); !slices.Equal(got, []string{vm}) {
				t.Fatalf("%s, %s: the runtime has %v", kind, step, got)
			}
			if got := text(rt.root(vm), "data/index.html"); got != "kept" || rt.mounted["vol1"] != vm {
				t.Fatalf("%s, %s: the old one reads %q", kind, step, got)
			}
			rt.check(t)
		}
	}
}

// A new VM that can't be destroyed may still write to the volume: the old one
// doesn't mount it again, and its services don't write beside it.
func TestVolumeStaysWithAVMThatCantBeDestroyed(t *testing.T) {
	n, rt := newVolNode(t, Config{})
	rt.fail = func(id, what string) string {
		if id == "sb1-b" && what == "mount" {
			return "no"
		}
		return ""
	}
	rt.onDestroy = func(_ context.Context, id string) error {
		if id == "sb1-b" {
			return errors.New("stuck")
		}
		return nil
	}
	rt.taken()
	if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildFailed {
		t.Fatalf("%+v", r)
	}
	if got := rt.taken(); slices.Contains(got, "sb1 mount") {
		t.Fatalf("mounted twice: %v", got)
	}
	again := func() {
		e, err := n.lock("sb1")
		if err != nil {
			t.Fatal(err)
		}
		if e.unsettled == nil {
			t.Fatal("nobody will try again")
		}
		e.unsettled.tried = time.Time{}
		e.op.Unlock()
		n.reap(t.Context())
	}
	again()
	if got := rt.taken(); slices.Contains(got, "sb1 mount") {
		t.Fatalf("mounted twice: %v", got)
	}
	// Once it is gone the reaper mounts the volume, as often as it takes, and
	// then starts the services.
	rt.onDestroy = nil
	e, _ := n.get("sb1")
	e.op.Lock()
	next := e.unsettled.next
	e.op.Unlock()
	n.discard(next)
	busy := true
	rt.fail = func(_, what string) string {
		if what == "mount" && busy {
			busy = false
			return "busy"
		}
		return ""
	}
	again()
	if rt.mounted["vol1"] != "" {
		t.Fatal("mounted")
	}
	again()
	if rt.mounted["vol1"] != "sb1" || e.unsettled != nil {
		t.Fatalf("not settled: %+v", e.unsettled)
	}
	rt.check(t)
}

// volKeeper leaves its VMs running when the node stops.
type volKeeper struct{ *volRuntime }

func (r *volKeeper) Keep(string) (*runtime.Kept, error) { return &runtime.Kept{}, nil }
func (r *volKeeper) Adopt(context.Context, runtime.Spec, *runtime.Kept) (bool, error) {
	return false, errors.New("no")
}
func (r *volKeeper) Release(id string)     { r.note(id + " released") }
func (r *volKeeper) SweepLeftovers() error { return nil }

// A node that stops has all volumes synced before it lets the VMs go, at once.
func TestStopSyncsVolumes(t *testing.T) {
	for _, keeps := range []bool{true, false} {
		rt := newVolRuntime(t)
		cfg := Config{Runtime: rt, StateDir: t.TempDir()}
		if keeps {
			cfg.Runtime = &volKeeper{rt}
		}
		n, _ := newRebuildNode(t, cfg)
		const count = 3
		for i := range count {
			id := fmt.Sprint("vol", i)
			if err := rt.CreateVolume(t.Context(), id, 64); err != nil {
				t.Fatal(err)
			}
			req := withVol(fmt.Sprint("sb", i))
			req.Volumes[0].Volume = id
			if _, err := n.Create(t.Context(), req); err != nil {
				t.Fatal(err)
			}
		}
		rt.taken()
		var all sync.WaitGroup // each waits for the others: one by one would hang
		all.Add(count)
		rt.fail = func(_, what string) string {
			if what == "sync" {
				all.Done()
				all.Wait()
			}
			return ""
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		got := rt.taken()
		if len(got) != 2*count {
			t.Fatalf("keeps %v: %v", keeps, got)
		}
		end := map[bool]string{true: " released", false: " destroyed"}[keeps]
		for i, s := range got {
			if want := map[bool]string{true: " sync", false: end}[i < count]; !strings.HasSuffix(s, want) {
				t.Fatalf("keeps %v: %v", keeps, got)
			}
		}
	}
}

func TestWhatASandboxWithAVolumeCant(t *testing.T) {
	snaps, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n, rt := newVolNode(t, Config{Snapshots: snaps, HibernateAfter: time.Nanosecond})
	ctx := t.Context()
	_, err = n.Fork(ctx, "sb1", "sb2")
	wantCode(t, "fork", err, proto.CodeNotSupported)
	_, err = n.ForkMany(ctx, "sb1", []proto.NodeForkRequest{{NewID: "a"}, {NewID: "b"}})
	wantCode(t, "forks", err, proto.CodeNotSupported)
	_, err = n.SnapshotForFork(ctx, "sb1", "sb2")
	wantCode(t, "a fork elsewhere", err, proto.CodeNotSupported)
	_, err = n.RestoreInPlace(ctx, "sb1", "snap1")
	wantCode(t, "restore", err, proto.CodeNotSupported)

	// It pauses, with its writes on the disk, and goes on; it never hibernates.
	rt.taken()
	if _, err := n.Pause(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := rt.taken(); !slices.Equal(got, []string{"sb1 sync"}) {
		t.Fatalf("%v", got)
	}
	time.Sleep(time.Millisecond)
	n.reap(ctx)
	if s, err := n.Get("sb1"); err != nil || s.State != proto.StatePaused {
		t.Fatalf("%+v, %v", s, err)
	}
	if s, err := n.Resume(ctx, "sb1"); err != nil || s.State != proto.StateRunning {
		t.Fatalf("%+v, %v", s, err)
	}
}

func TestVolumeRoutes(t *testing.T) {
	n, _ := newVolNode(t, Config{})
	call := func(n *Node, method, path, body string, want int, code string) {
		t.Helper()
		rec := httptest.NewRecorder()
		n.Handler().ServeHTTP(rec, httptest.NewRequest(method, "/internal/v1/volumes"+path, strings.NewReader(body)))
		var e proto.Error
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		if rec.Code != want || e.Code != code {
			t.Fatalf("%s %s %s: %d %s, want %d %q", method, path, body, rec.Code, rec.Body, want, code)
		}
	}
	call(n, "POST", "", `{"id":"vol2","size_mib":64}`, 204, "")
	call(n, "POST", "", `{"id":"vol3","size_mib":1}`, 400, "")
	call(n, "POST", "", `{"id":"../vol3","size_mib":64}`, 500, "")
	call(n, "PATCH", "/vol2", `{"size_mib":128}`, 204, "")
	call(n, "PATCH", "/vol1", `{"size_mib":128}`, 409, proto.CodeVolumeInUse)
	call(n, "DELETE", "/vol1", "", 409, proto.CodeVolumeInUse)
	call(n, "DELETE", "/vol2", "", 204, "")
	if !slices.Contains(n.features(), proto.NodeFeatureVolumes) || slices.Contains(proto.NodeFeatures, proto.NodeFeatureVolumes) {
		t.Error("features")
	}

	plain, _ := newRebuildNode(t, Config{})
	call(plain, "POST", "", `{"id":"vol2","size_mib":64}`, 409, proto.CodeNotSupported)
	if slices.Contains(plain.features(), proto.NodeFeatureVolumes) {
		t.Error("a node without volumes says that it has them")
	}
	_, err := plain.Create(t.Context(), withVol("sb1"))
	wantCode(t, "create", err, proto.CodeNotSupported)
	if got := fmt.Sprint(plain.List()); got != "[]" {
		t.Errorf("left %s", got)
	}
}

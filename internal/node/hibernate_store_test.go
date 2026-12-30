package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

const (
	testEnvSecret  = "env-secret-7c1f"
	testCredSecret = "cred-secret-93ab"
)

var testPolicy = proto.EgressPolicy{
	AllowDomains: []string{"api.example.com"},
	Credentials:  []proto.Credential{{Domain: "api.example.com", Header: "Authorization", Value: testCredSecret, AllowHTTP: true}},
	InterceptTLS: true,
	BlockPrivate: new(bool), // false: not the same as absent
}

// hostDisk is what a node's process leaves to the next one.
type hostDisk struct{ state, snaps string }

func newHostDisk(t testing.TB) hostDisk { return hostDisk{t.TempDir(), t.TempDir()} }

// crashed is the disk as the next process would find it if this one were
// killed now.
func (d hostDisk) crashed(t *testing.T) hostDisk {
	t.Helper()
	c := newHostDisk(t)
	for from, to := range map[string]string{d.state: c.state, d.snaps: c.snaps} {
		if err := os.CopyFS(to, os.DirFS(from)); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func (d hostDisk) record(id string) string { return filepath.Join(d.state, "hibernated", id+".rec") }

// files lists what d has about sandboxes; only leaves the lock and the key out.
func (d hostDisk) files(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, root := range []string{filepath.Join(d.state, "hibernated"), filepath.Join(d.snaps, "sandboxes")} {
		err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !e.IsDir() && e.Name() != ".lock" {
				out = append(out, strings.TrimPrefix(p, filepath.Dir(root)))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// start starts a node on d. Its log goes to the returned buffer until New
// returns.
func (d hostDisk) start(t *testing.T, cfg Config) (*Node, *hookRuntime, string) {
	t.Helper()
	rt := &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}
	n, log := d.startOn(t, cfg, rt, rt)
	return n, rt, log
}

// startOn is start with r, which is rt or wraps it.
func (d hostDisk) startOn(t *testing.T, cfg Config, r runtime.Runtime, rt *hookRuntime) (*Node, string) {
	t.Helper()
	if cfg.Snapshots == nil {
		disk, err := snapshot.NewDisk(d.snaps)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Snapshots = disk
	}
	var log bytes.Buffer
	out := &switchWriter{w: &log}
	cfg.ID, cfg.Runtime, cfg.StateDir, cfg.HibernateAfter = "n1", r, d.state, time.Nanosecond
	cfg.Logger = slog.New(slog.NewTextHandler(out, nil))
	n := New(cfg)
	out.w = io.Discard
	t.Cleanup(func() {
		rt.onDestroy = nil
		n.Close()
	})
	return n, log.String()
}

type switchWriter struct{ w io.Writer }

func (s *switchWriter) Write(b []byte) (int, error) { return s.w.Write(b) }

func createWithSecrets(t *testing.T, n *Node, id string) {
	t.Helper()
	p := clonePolicy(&testPolicy)
	_, err := n.Create(context.Background(), proto.NodeCreateRequest{
		ID: id, Template: "base", Env: map[string]string{"API_KEY": testEnvSecret}, VCPUs: 2, MemoryMiB: 256, DiskMiB: 9000, Egress: p,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func hibernate(t *testing.T, n *Node, id string) {
	t.Helper()
	if _, err := n.Pause(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	// A client has its whole answer a moment before the node counts the request
	// as closed, and a sandbox with an open request is left for the next tick.
	n.mu.Lock()
	e := n.sbx[id]
	n.mu.Unlock()
	for deadline := time.Now().Add(5 * time.Second); e.open.Load() > 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	n.reap(context.Background())
	if s, err := n.Get(id); err != nil || s.State != proto.StateHibernated {
		t.Fatalf("not hibernated: %+v (%v)", s, err)
	}
}

func heldIDs(t *testing.T, n *Node) []string {
	t.Helper()
	ids := n.held()
	if ids == nil {
		t.Fatal("the node can't say what it holds")
	}
	return *ids
}

// checkResumes resumes a hibernated sandbox and checks what the runtime got.
func checkResumes(t *testing.T, n *Node, rt *hookRuntime, id string, policy proto.EgressPolicy) {
	t.Helper()
	if s, err := n.Get(id); err != nil || s.State != proto.StateHibernated {
		t.Fatalf("sandbox: %+v (%v), want it hibernated", s, err)
	}
	s, err := n.Resume(context.Background(), id)
	if err != nil || s.State != proto.StateRunning {
		t.Fatalf("resume: %+v (%v)", s, err)
	}
	spec := rt.spec(id)
	if spec.Template != "base" || spec.VCPUs != 2 || spec.MemoryMiB != 256 || spec.DiskMiB != 9000 || spec.Env["API_KEY"] != testEnvSecret || spec.Env["SAFEPIT_CA_CERT"] == "" {
		t.Errorf("restored with another spec: template %q, %d vcpus, %d MiB, disk %d MiB, %d env variables", spec.Template, spec.VCPUs, spec.MemoryMiB, spec.DiskMiB, len(spec.Env))
	}
	e, _ := n.get(id)
	if spec.EgressAddr == "" || spec.EgressAddr != e.egressAddr {
		t.Errorf("egress address %q, the proxy listens on %q", spec.EgressAddr, e.egressAddr)
	}
	if !reflect.DeepEqual(*e.policy, policy) {
		t.Error("restored with another egress policy")
	}
}

// The next process resumes what this one left hibernated, whether it was
// stopped or killed.
func TestHibernatedSandboxSurvivesARestart(t *testing.T) {
	for _, how := range []string{"stopped", "killed"} {
		t.Run(how, func(t *testing.T) {
			d := newHostDisk(t)
			n, _, _ := d.start(t, Config{})
			createWithSecrets(t, n, "sb1")
			hibernate(t, n, "sb1")
			before, _ := n.Get("sb1")
			if how == "stopped" {
				if err := n.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				d = d.crashed(t)
			}
			n2, rt2, _ := d.start(t, Config{})
			if got := heldIDs(t, n2); !slices.Equal(got, []string{"sb1"}) {
				t.Fatalf("held after the restart: %v", got)
			}
			if after, _ := n2.Get("sb1"); !after.LastActive.Equal(before.LastActive) {
				t.Errorf("last activity %v, was %v", after.LastActive, before.LastActive)
			}
			checkResumes(t, n2, rt2, "sb1", testPolicy)
		})
	}
}

// deleteHookStore calls onDelete before each delete.
type deleteHookStore struct {
	*snapshot.Disk
	onDelete func(key string)
}

func (s *deleteHookStore) Delete(ctx context.Context, key string) error {
	if s.onDelete != nil {
		s.onDelete(key)
	}
	return s.Disk.Delete(ctx, key)
}

// A crash between any two steps of a sandbox's life leaves either exactly the
// memory of its last hibernation or no trace of it: never a snapshot that is
// half there or that the sandbox has moved on from.
func TestCrashBetweenAnyTwoSteps(t *testing.T) {
	d := newHostDisk(t)
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		t.Fatal(err)
	}
	store := &deleteHookStore{Disk: disk}
	n, rt, _ := d.start(t, Config{Snapshots: store})

	type crash struct {
		at   string
		disk hostDisk
	}
	var crashes []crash
	phase := ""
	at := func(step string) { crashes = append(crashes, crash{phase + ": " + step, d.crashed(t)}) }
	n.records.atStep = at
	memory := ""
	rt.onSnapshot = func(ctx context.Context, id, prefix string) error {
		at("snapshot half-written")
		_, err := store.Put(ctx, prefix+"mem.bin", strings.NewReader(memory))
		return err
	}
	rt.onDestroy = func(context.Context, string) error { at("before the VM goes"); return nil }
	var restoreErr error
	rt.onRestore = func(context.Context, string) error { at("before the VM is back"); return restoreErr }
	store.onDelete = func(key string) { at("before deleting " + filepath.Base(key)) }
	ctx := context.Background()

	createWithSecrets(t, n, "sb1")
	phase, memory = "first hibernation", "first"
	hibernate(t, n, "sb1")
	at("done")
	phase, restoreErr = "failed resume", errors.New("no")
	if _, err := n.Resume(ctx, "sb1"); err == nil {
		t.Fatal("resume succeeded")
	}
	at("done")
	phase, restoreErr = "resume", nil
	rt.onDial = func(string) { rt.onDial = nil; at("VM back") }
	if _, err := n.Resume(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	at("done")
	phase, memory = "second hibernation", "second"
	hibernate(t, n, "sb1")
	at("done")
	phase = "destroy"
	if err := n.Destroy(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	at("done")

	// What the next process finds; "" is nothing.
	want := map[string]string{
		"first hibernation: marked":                            "",
		"first hibernation: snapshot half-written":             "",
		"first hibernation: snapshot on disk":                  "",
		"first hibernation: record not written":                "",
		"first hibernation: record in a temporary file":        "",
		"first hibernation: record written, mark still there":  "first",
		"first hibernation: before the VM goes":                "first",
		"first hibernation: done":                              "first",
		"failed resume: before the VM is back":                 "",
		"failed resume: before the VM goes":                    "first",
		"failed resume: done":                                  "first",
		"resume: before the VM is back":                        "",
		"resume: VM back":                                      "",
		"resume: done":                                         "",
		"second hibernation: marked":                           "",
		"second hibernation: snapshot half-written":            "",
		"second hibernation: snapshot on disk":                 "",
		"second hibernation: record not written":               "",
		"second hibernation: record in a temporary file":       "",
		"second hibernation: record written, mark still there": "second",
		"second hibernation: before the VM goes":               "second",
		"second hibernation: done":                             "second",
		"destroy: before deleting manifest.json":               "",
		"destroy: before deleting mem.bin":                     "",
		"destroy: done":                                        "",
	}
	for _, c := range crashes {
		mem, ok := want[c.at]
		if !ok {
			t.Errorf("a step the test does not know: %s", c.at)
			continue
		}
		delete(want, c.at)
		t.Run(c.at, func(t *testing.T) {
			n, rt, _ := c.disk.start(t, Config{})
			if mem == "" {
				if got := heldIDs(t, n); len(got) != 0 {
					t.Fatalf("held: %v, want nothing", got)
				}
				if got := c.disk.files(t); len(got) != 0 {
					t.Fatalf("left on disk: %v", got)
				}
				return
			}
			var got []byte
			rt.onRestore = func(ctx context.Context, id string) (err error) {
				got, err = os.ReadFile(filepath.Join(c.disk.snaps, "sandboxes", id, "hibernate", "mem.bin"))
				return err
			}
			checkResumes(t, n, rt, "sb1", testPolicy)
			if string(got) != mem {
				t.Fatalf("resumed with the memory %q, want %q", got, mem)
			}
			if err := n.Destroy(context.Background(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if got := c.disk.files(t); len(got) != 0 {
				t.Fatalf("left on disk after a destroy: %v", got)
			}
		})
	}
	for step := range want {
		t.Errorf("never reached: %s", step)
	}
}

// The snapshot is made to last before the record that vouches for it.
func TestSnapshotIsSyncedBeforeTheRecord(t *testing.T) {
	d := newHostDisk(t)
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		t.Fatal(err)
	}
	s := &syncStore{Disk: disk, err: errors.New("disk full")}
	n, _, _ := d.start(t, Config{Snapshots: s})
	createWithSecrets(t, n, "sb1")
	if _, err := n.Pause(context.Background(), "sb1"); err != nil {
		t.Fatal(err)
	}
	n.reap(context.Background())
	if v, _ := n.Get("sb1"); v.State != proto.StatePaused {
		t.Fatalf("%s, although its snapshot isn't safe", v.State)
	}
	if _, err := os.Stat(d.record("sb1")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a record for a snapshot that isn't safe (%v)", err)
	}
	want := []string{"sandboxes/sb1/hibernate/manifest.json", "sandboxes/sb1/hibernate/mem.bin"}
	if !slices.Equal(s.keys, want) {
		t.Fatalf("synced %v, want %v", s.keys, want)
	}
	s.err = nil
	n.reap(context.Background())
	if v, _ := n.Get("sb1"); v.State != proto.StateHibernated {
		t.Fatalf("%s after the disk works again", v.State)
	}
}

type syncStore struct {
	*snapshot.Disk
	keys []string
	err  error
}

func (s *syncStore) Sync(ctx context.Context, keys []string) error {
	s.keys = keys
	if s.err != nil {
		return s.err
	}
	return s.Disk.Sync(ctx, keys)
}

// A record that can't be used costs its own sandbox and nothing else, and
// nothing on disk is replaced.
func TestUnreadableRecordCostsOnlyItsSandbox(t *testing.T) {
	flip := func(b []byte) []byte { b[len(b)/2] ^= 1; return b }
	cases := map[string]struct {
		damage func(t *testing.T, d hostDisk)
		held   []string
	}{
		"damaged": {func(t *testing.T, d hostDisk) { edit(t, d.record("sb1"), flip) }, []string{"sb2"}},
		"cut short": {func(t *testing.T, d hostDisk) {
			edit(t, d.record("sb1"), func(b []byte) []byte { return b[:len(recordHeader)+20] })
		}, []string{"sb2"}},
		"empty": {func(t *testing.T, d hostDisk) { edit(t, d.record("sb1"), func([]byte) []byte { return nil }) }, []string{"sb2"}},
		"another version": {func(t *testing.T, d hostDisk) {
			edit(t, d.record("sb1"), func(b []byte) []byte { return bytes.Replace(b, []byte("v1\n"), []byte("v9\n"), 1) })
		}, []string{"sb2"}},
		"another sandbox's": {func(t *testing.T, d hostDisk) {
			b, err := os.ReadFile(d.record("sb2"))
			if err != nil {
				t.Fatal(err)
			}
			edit(t, d.record("sb1"), func([]byte) []byte { return b })
		}, []string{"sb2"}},
		"another key": {func(t *testing.T, d hostDisk) {
			edit(t, filepath.Join(d.state, "hibernate-key"), func([]byte) []byte { return []byte(strings.Repeat("ab", 32) + "\n") })
		}, nil},
		"bad key": {func(t *testing.T, d hostDisk) {
			edit(t, filepath.Join(d.state, "hibernate-key"), func([]byte) []byte { return []byte("not a key") })
		}, nil},
		"no key": {func(t *testing.T, d hostDisk) {
			if err := os.Remove(filepath.Join(d.state, "hibernate-key")); err != nil {
				t.Fatal(err)
			}
		}, nil},
	}
	base := newHostDisk(t)
	n, _, _ := base.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	createWithSecrets(t, n, "sb2")
	hibernate(t, n, "sb1")
	if s, _ := n.Get("sb2"); s.State != proto.StateHibernated {
		hibernate(t, n, "sb2")
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			d := base.crashed(t)
			c.damage(t, d)
			before := contents(t, d)
			n, rt, log := d.start(t, Config{SnapshotsPrivate: true})
			if got := heldIDs(t, n); !slices.Equal(got, c.held) && len(got)+len(c.held) > 0 {
				t.Fatalf("held %v, want %v", got, c.held)
			}
			if !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "sandbox=sb1") || !strings.Contains(log, d.record("sb1")) {
				t.Errorf("the log does not say what is lost and where it is:\n%s", log)
			}
			if strings.Contains(log, testEnvSecret) || strings.Contains(log, testCredSecret) {
				t.Error("a secret in the log")
			}
			if !reflect.DeepEqual(contents(t, d), before) {
				t.Error("the node changed the files")
			}
			for _, id := range c.held {
				checkResumes(t, n, rt, id, testPolicy)
			}
			// The node goes on working.
			mustCreate(t, n, "sb3")
		})
	}
}

func edit(t *testing.T, path string, f func([]byte) []byte) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, f(b), 0o600); err != nil {
		t.Fatal(err)
	}
}

func contents(t *testing.T, d hostDisk) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, root := range []string{d.state, d.snaps} {
		err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			m[p] = string(b)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// A key file that isn't a key is never replaced: it may be the only way back
// to older records. The sandbox stays paused instead.
func TestBadKeyIsNotReplaced(t *testing.T) {
	d := newHostDisk(t)
	key := filepath.Join(d.state, "hibernate-key")
	if err := os.WriteFile(key, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, _, _ := d.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	n.Pause(context.Background(), "sb1")
	n.reap(context.Background())
	if s, _ := n.Get("sb1"); s.State != proto.StatePaused {
		t.Fatalf("state %s, want paused: nothing could resume it after a restart", s.State)
	}
	if b, _ := os.ReadFile(key); string(b) != "damaged" {
		t.Fatal("the key file was replaced")
	}
}

// A node that can't read its records says "can't tell": with an empty list
// the gateway would give up all its hibernated sandboxes for good.
func TestUnreadableDirectoryIsNotAnEmptyOne(t *testing.T) {
	cases := map[string]func(t *testing.T, d hostDisk){
		"directory": func(t *testing.T, d hostDisk) {
			dir := filepath.Join(d.state, "hibernated")
			if err := errors.Join(os.Rename(dir, dir+".old"), os.WriteFile(dir, nil, 0o600)); err != nil {
				t.Fatal(err)
			}
		},
		"key": func(t *testing.T, d hostDisk) {
			key := filepath.Join(d.state, "hibernate-key")
			if err := errors.Join(os.Remove(key), os.Mkdir(key, 0o700)); err != nil {
				t.Fatal(err)
			}
		},
		"used by another node": func(t *testing.T, d hostDisk) { d.start(t, Config{}) },
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			d := newHostDisk(t)
			n, _, _ := d.start(t, Config{})
			createWithSecrets(t, n, "sb1")
			hibernate(t, n, "sb1")
			d = d.crashed(t)
			spoil(t, d)
			before := contents(t, d)
			n2, _, log := d.start(t, Config{SnapshotsPrivate: true})
			if got := n2.held(); got != nil {
				t.Fatalf("held %v, want \"can't tell\"", *got)
			}
			if !strings.Contains(log, "level=ERROR") {
				t.Error("nothing in the log")
			}
			// "Not found" would make the gateway forget a sandbox that may be there.
			_, resumeErr := n2.Resume(context.Background(), "sb1")
			for what, err := range map[string]error{"resume": resumeErr, "destroy": n2.Destroy(context.Background(), "sb1")} {
				if err == nil || errors.Is(err, runtime.ErrNotFound) {
					t.Errorf("%s: %v, want an error that is not \"not found\"", what, err)
				}
			}
			mustCreate(t, n2, "sb2")
			n2.Pause(context.Background(), "sb2")
			n2.reap(context.Background())
			if s, _ := n2.Get("sb2"); s.State != proto.StatePaused {
				t.Errorf("a new sandbox is %s, want it left paused", s.State)
			}
			n2.Destroy(context.Background(), "sb2")
			if !reflect.DeepEqual(contents(t, d), before) {
				t.Error("the node changed the files")
			}
		})
	}
}

// flakyStore can't answer about its blobs.
type flakyStore struct{ *snapshot.Disk }

func (flakyStore) Stat(context.Context, string) (snapshot.Info, error) {
	return snapshot.Info{}, errors.New("connection refused")
}

func TestRecordWithoutSnapshot(t *testing.T) {
	d := newHostDisk(t)
	n, _, _ := d.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	hibernate(t, n, "sb1")

	t.Run("missing", func(t *testing.T) {
		d := d.crashed(t)
		if err := os.Remove(filepath.Join(d.snaps, "sandboxes", "sb1", "hibernate", "mem.bin")); err != nil {
			t.Fatal(err)
		}
		n, _, log := d.start(t, Config{})
		if got := heldIDs(t, n); len(got) != 0 {
			t.Fatalf("held %v", got)
		}
		if got := d.files(t); len(got) != 0 {
			t.Fatalf("left on disk: %v", got)
		}
		if !strings.Contains(log, "sandbox=sb1") {
			t.Error("not in the log")
		}
	})
	t.Run("store down", func(t *testing.T) {
		d := d.crashed(t)
		disk, err := snapshot.NewDisk(d.snaps)
		if err != nil {
			t.Fatal(err)
		}
		n, _, _ := d.start(t, Config{Snapshots: flakyStore{disk}})
		if got := heldIDs(t, n); !slices.Equal(got, []string{"sb1"}) {
			t.Fatalf("held %v: an outage of the store must not lose sandboxes", got)
		}
	})
}

// hibernated leaves count records of hibernated sandboxes on d, sb0000 and so on,
// and has put make each object of their snapshots.
func (d hostDisk) hibernated(t testing.TB, count, parts int, put func(key string)) {
	t.Helper()
	s := newHibernateStore(d.state)
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range count {
		id := fmt.Sprintf("sb%04d", i)
		m := &snapshot.Manifest{SandboxID: id, Runtime: "bindfake", Parts: map[string]string{}}
		for p := range parts {
			name := fmt.Sprintf("part%d", p)
			m.Parts[name] = hibernatePrefix(id) + name
		}
		for _, key := range snapshotKeys(id, m) {
			put(key)
		}
		if err := s.save(id, &hibernateRecord{Spec: runtime.Spec{ID: id, Template: "base"}, Egress: &proto.EgressPolicy{}, Manifest: m, LastActive: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
}

// askedStore calls onStat before each Stat, and onList before each List. It is
// no TreeStore, like S3.
type askedStore struct {
	snapshot.SnapshotStore
	onStat func(ctx context.Context, key string) error
	onList func(ctx context.Context)
}

func (s askedStore) Stat(ctx context.Context, key string) (snapshot.Info, error) {
	if s.onStat != nil {
		if err := s.onStat(ctx, key); err != nil {
			return snapshot.Info{}, err
		}
	}
	return s.SnapshotStore.Stat(ctx, key)
}

func (s askedStore) List(ctx context.Context, prefix string) ([]snapshot.Info, error) {
	if s.onList != nil {
		s.onList(ctx)
	}
	return s.SnapshotStore.List(ctx, prefix)
}

// A starting node asks about many snapshots at once, but not about all of them,
// and each answer counts for its own sandbox.
func TestStartAsksAboutManySnapshotsAtOnce(t *testing.T) {
	d := newHostDisk(t)
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		t.Fatal(err)
	}
	const count = loadParallel + 6
	const missing, unknown, unreadable = "sb0003", "sb0005", "sb0007"
	d.hibernated(t, count, 1, func(key string) {
		if key == hibernatePrefix(missing)+"part0" {
			return
		}
		if _, err := disk.Put(t.Context(), key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	})
	if err := os.WriteFile(d.record(unreadable), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	var (
		mu               sync.Mutex
		now, most, asked int
		full             = make(chan struct{})
	)
	n, _, log := d.start(t, Config{Snapshots: askedStore{SnapshotStore: disk, onStat: func(ctx context.Context, key string) error {
		mu.Lock()
		now++
		most = max(most, now)
		if asked++; asked == loadParallel-1 { // one of the first can't be read, and is not asked about
			close(full)
		}
		mu.Unlock()
		defer func() { mu.Lock(); now--; mu.Unlock() }()
		select {
		case <-full: // the first ones wait for each other
		case <-ctx.Done():
			return ctx.Err()
		}
		if strings.HasPrefix(key, hibernatePrefix(unknown)) {
			return errors.New("connection refused")
		}
		return nil
	}}})
	if most < loadParallel-1 || most > loadParallel {
		t.Errorf("at most %d snapshots asked about at once, want %d", most, loadParallel)
	}
	held := heldIDs(t, n)
	if len(held) != count-2 || slices.Contains(held, missing) || slices.Contains(held, unreadable) || !slices.Contains(held, unknown) {
		t.Errorf("held %d of %d: %v", len(held), count, held)
	}
	for _, id := range held {
		if e, _ := n.get(id); e.manifest.SandboxID != id || e.vm() != id {
			t.Errorf("%s has the record of %s", id, e.manifest.SandboxID)
		}
	}
	files := d.files(t)
	if !slices.Contains(files, "/hibernated/"+unreadable+recordSuffix) || !slices.Contains(files, "/"+hibernatePrefix(unreadable)+"part0") {
		t.Error("the record that can't be read, or its snapshot, is gone")
	}
	if slices.ContainsFunc(files, func(f string) bool { return strings.Contains(f, missing) }) {
		t.Errorf("something of %s is left: %v", missing, files)
	}
	for _, want := range []string{"its snapshot is not in the store\" sandbox=" + missing, "could not check the snapshot of a hibernated sandbox\" sandbox=" + unknown} {
		if strings.Count(log, want) != 1 {
			t.Errorf("the log does not say once: %s", want)
		}
	}
}

// Checks that used up their time leave the clean-up its own: otherwise what is
// marked for it stays in the bucket for good.
func TestStartCleansUpInItsOwnTime(t *testing.T) {
	d := newHostDisk(t)
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		t.Fatal(err)
	}
	put := func(key string) {
		if _, err := disk.Put(t.Context(), key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	d.hibernated(t, 1, 1, put)
	put(hibernatePrefix("dead") + "mem.bin")
	if err := os.WriteFile(filepath.Join(d.state, "hibernated", "dead"+staleSuffix), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var checks context.Context
	var mu sync.Mutex
	listed := false
	d.start(t, Config{Snapshots: ctxStore{askedStore{SnapshotStore: disk,
		onStat: func(ctx context.Context, _ string) error {
			mu.Lock()
			defer mu.Unlock()
			checks = ctx
			return nil
		},
		onList: func(ctx context.Context) {
			mu.Lock()
			defer mu.Unlock()
			if listed = true; checks == nil || checks.Err() == nil {
				t.Error("the clean-up runs in the time of the checks")
			}
			if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
				t.Errorf("the time of the clean-up: bounded %v, %v", ok, ctx.Err())
			}
		},
	}}})
	if !listed {
		t.Error("nothing was cleaned up")
	}
	if files := d.files(t); slices.ContainsFunc(files, func(f string) bool { return strings.Contains(f, "dead") }) {
		t.Errorf("left: %v", files)
	}
}

// The start of a node with 100 hibernated sandboxes, whose snapshots have 4
// objects each, on a bucket that takes 30 ms to answer.
func BenchmarkStartHibernated(b *testing.B) {
	d := newHostDisk(b)
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		b.Fatal(err)
	}
	const count = 100
	d.hibernated(b, count, 3, func(key string) {
		if _, err := disk.Put(b.Context(), key, strings.NewReader("x")); err != nil {
			b.Fatal(err)
		}
	})
	store := askedStore{SnapshotStore: disk, onStat: func(ctx context.Context, _ string) error {
		select {
		case <-time.After(30 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	for b.Loop() {
		n := New(Config{ID: "n1", Runtime: &hookRuntime{bindRuntime: newBindRuntime(b), live: map[string]bool{}}, Snapshots: store,
			StateDir: d.state, HibernateAfter: time.Hour, Logger: slog.New(slog.DiscardHandler)})
		b.StopTimer()
		if n.Count() != count {
			b.Fatalf("%d of %d sandboxes are back", n.Count(), count)
		}
		if err := n.Close(); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// Snapshots without a record: gone from the node's own store, untouched in one
// that others may use.
func TestLeftoverSnapshots(t *testing.T) {
	for name, private := range map[string]bool{"own store": true, "someone else's store": false} {
		t.Run(name, func(t *testing.T) {
			d := newHostDisk(t)
			dir := filepath.Join(d.snaps, "sandboxes", "old", "hibernate")
			other := filepath.Join(d.snaps, "templates")
			if err := errors.Join(os.MkdirAll(dir, 0o700), os.MkdirAll(other, 0o700),
				os.WriteFile(filepath.Join(dir, "mem.bin"), []byte("x"), 0o600),
				os.WriteFile(filepath.Join(dir, ".put-1"), []byte("x"), 0o600),
				os.WriteFile(filepath.Join(other, "t"), []byte("x"), 0o600)); err != nil {
				t.Fatal(err)
			}
			d.start(t, Config{SnapshotsPrivate: private})
			if got := d.files(t); (len(got) == 0) != private {
				t.Errorf("left: %v", got)
			}
			if _, err := os.Stat(filepath.Join(other, "t")); err != nil {
				t.Error(err)
			}
		})
	}
}

// A store that is not a directory (S3) works the same, and only the marked
// sandbox's keys are touched.
func TestObjectStoreCleansOnlyItsOwn(t *testing.T) {
	d := newHostDisk(t)
	disk, err := snapshot.NewDisk(d.snaps)
	if err != nil {
		t.Fatal(err)
	}
	store := ctxStore{disk}
	n, _, _ := d.start(t, Config{Snapshots: store})
	createWithSecrets(t, n, "sb1")
	hibernate(t, n, "sb1")
	if _, err := n.Resume(context.Background(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), "sandboxes/other/hibernate/mem.bin", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	d = d.crashed(t)
	if disk, err = snapshot.NewDisk(d.snaps); err != nil {
		t.Fatal(err)
	}
	n2, _, _ := d.start(t, Config{Snapshots: ctxStore{disk}, SnapshotsPrivate: true})
	if got := heldIDs(t, n2); len(got) != 0 {
		t.Fatalf("held %v", got)
	}
	if got := d.files(t); !slices.Equal(got, []string{"/sandboxes/other/hibernate/mem.bin"}) {
		t.Fatalf("in the store and the state directory: %v", got)
	}
}

func TestCloseKeepsOnlyTheHibernated(t *testing.T) {
	d := newHostDisk(t)
	n, rt, _ := d.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	hibernate(t, n, "sb1")
	// sb2 is hibernated but for its VM, which refuses to go for now.
	createWithSecrets(t, n, "sb2")
	n.Pause(context.Background(), "sb2")
	rt.onDestroy = func(context.Context, string) error { return errors.New("busy") }
	n.reap(context.Background())
	rt.onDestroy = nil
	// sb3 ran since its last hibernation.
	createWithSecrets(t, n, "sb3")
	n.Pause(context.Background(), "sb3")
	n.reapOne(context.Background(), n.sbx["sb3"])
	if _, err := n.Resume(context.Background(), "sb3"); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, n, "sb4")
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sb2", "sb3", "sb4"} {
		if rt.isLive(id) {
			t.Errorf("%s still runs", id)
		}
	}
	if _, err := n.Create(context.Background(), proto.NodeCreateRequest{ID: "sb5"}); err == nil {
		t.Error("a closed node took a sandbox")
	}
	if _, err := n.Resume(context.Background(), "sb1"); err == nil {
		t.Error("a closed node resumed a sandbox")
	}
	n2, rt2, _ := d.start(t, Config{})
	if got := heldIDs(t, n2); !slices.Equal(got, []string{"sb1", "sb2"}) {
		t.Fatalf("held after the restart: %v", got)
	}
	for _, f := range d.files(t) {
		if strings.Contains(f, "sb3") || strings.Contains(f, "sb4") {
			t.Errorf("left on disk: %s", f)
		}
	}
	checkResumes(t, n2, rt2, "sb1", testPolicy)
	checkResumes(t, n2, rt2, "sb2", testPolicy)
}

// Without a directory that outlives it, a node leaves nothing behind.
func TestCloseWithoutStateDirLeavesNothing(t *testing.T) {
	n, _ := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	createWithSecrets(t, n, "sb1")
	hibernate(t, n, "sb1")
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if got := blobs(t, n, "sandboxes/"); len(got) != 0 {
		t.Fatalf("left in the store: %v", got)
	}
}

func TestHibernatedSandboxesCountAfterARestart(t *testing.T) {
	d := newHostDisk(t)
	n, _, _ := d.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	createWithSecrets(t, n, "sb2")
	hibernate(t, n, "sb1")
	n.Pause(context.Background(), "sb2")
	n.reap(context.Background())
	n.Close()
	// The operator made the node smaller meanwhile.
	n2, _, _ := d.start(t, Config{Capacity: 1})
	if n2.Count() != 2 {
		t.Fatalf("count %d, want 2", n2.Count())
	}
	if _, err := n2.Create(context.Background(), proto.NodeCreateRequest{ID: "sb3"}); err == nil {
		t.Fatal("a full node took one more")
	}
	if err := n2.Destroy(context.Background(), "sb1"); err != nil {
		t.Fatal(err)
	}
	for _, f := range d.files(t) {
		if strings.Contains(f, "sb1") {
			t.Errorf("left on disk: %s", f)
		}
	}
}

func TestEgressOfAHibernatedSandboxIsSaved(t *testing.T) {
	d := newHostDisk(t)
	n, _, _ := d.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	hibernate(t, n, "sb1")
	p := proto.EgressPolicy{AllowDomains: []string{"other.example.com"}, InterceptTLS: true}
	if err := n.SetEgress("sb1", p); err != nil {
		t.Fatal(err)
	}
	d2 := d.crashed(t)
	n2, rt2, _ := d2.start(t, Config{})
	checkResumes(t, n2, rt2, "sb1", p)

	// One that can't be saved isn't accepted either: it would silently be
	// undone by a restart.
	edit(t, filepath.Join(d.state, "hibernate-key"), func([]byte) []byte { return []byte("damaged") })
	if err := n.SetEgress("sb1", testPolicy); err == nil {
		t.Fatal("accepted a policy that could not be saved")
	}
	if e, _ := n.get("sb1"); !reflect.DeepEqual(*e.policy, p) {
		t.Fatal("the policy changed although the change failed")
	}
}

// A sandbox whose record can't be invalidated must not run: a crash would
// bring back its old state.
func TestResumeAndDestroyNeedTheRecordGone(t *testing.T) {
	d := newHostDisk(t)
	n, rt, _ := d.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	hibernate(t, n, "sb1")
	stale := filepath.Join(d.state, "hibernated", "sb1.stale")
	if err := os.MkdirAll(filepath.Join(stale, "x"), 0o700); err != nil { // rename fails
		t.Fatal(err)
	}
	if _, err := n.Resume(context.Background(), "sb1"); err == nil || rt.isLive("sb1") {
		t.Fatalf("resumed (%v)", err)
	}
	// What the runtime makes for the proxy is removed by the start that comes
	// next, and by nothing else.
	if _, err := os.Stat(filepath.Join(rt.dir, "sb1.sock")); err == nil {
		t.Error("the proxy of a sandbox that did not start is open")
	}
	if err := n.Destroy(context.Background(), "sb1"); err == nil {
		t.Fatal("destroyed, but the next start would bring it back")
	}
	if err := os.RemoveAll(stale); err != nil {
		t.Fatal(err)
	}
	checkResumes(t, n, rt, "sb1", testPolicy)
}

// A sandbox that can't be resumed because its proxy can't listen is still
// hibernated, also for the next process.
func TestResumeWithoutAProxyKeepsTheRecord(t *testing.T) {
	d := newHostDisk(t)
	n, rt, _ := d.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	hibernate(t, n, "sb1")
	sock := filepath.Join(rt.dir, "sb1.sock")
	if err := os.MkdirAll(filepath.Join(sock, "x"), 0o700); err != nil { // listen fails
		t.Fatal(err)
	}
	if _, err := n.Resume(context.Background(), "sb1"); err == nil || rt.isLive("sb1") {
		t.Fatalf("resumed (%v)", err)
	}
	if err := os.RemoveAll(sock); err != nil {
		t.Fatal(err)
	}
	n.Close()
	n, rt, _ = d.start(t, Config{})
	checkResumes(t, n, rt, "sb1", testPolicy)
}

// A node that now has another runtime says so, and keeps the sandbox: the
// operator can go back.
func TestSnapshotOfAnotherRuntimeIsKept(t *testing.T) {
	d := newHostDisk(t)
	n, _, _ := d.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	hibernate(t, n, "sb1")
	n.Close()
	key, err := n.records.key(false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := n.records.read(key, "sb1")
	if err != nil {
		t.Fatal(err)
	}
	r.Manifest.Runtime = "firecracker"
	if err := n.records.save("sb1", r); err != nil {
		t.Fatal(err)
	}
	n2, rt2, log := d.start(t, Config{})
	if !strings.Contains(log, "level=WARN") || !strings.Contains(log, "firecracker") {
		t.Errorf("not in the log:\n%s", log)
	}
	_, err = n2.Resume(context.Background(), "sb1")
	var pub publicError
	if !errors.As(err, &pub) || !strings.Contains(err.Error(), "firecracker") {
		t.Fatalf("resume: %v", err)
	}
	if rt2.isLive("sb1") {
		t.Fatal("it runs")
	}
	if _, err := os.Stat(d.record("sb1")); err != nil {
		t.Fatal(err)
	}
}

func TestRecordsAreEncryptedAndPrivate(t *testing.T) {
	d := newHostDisk(t)
	n, _, _ := d.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	hibernate(t, n, "sb1")
	if _, err := os.Stat(d.record("sb1")); err != nil {
		t.Fatal(err)
	}
	for path, b := range contents(t, d) {
		for _, secret := range []string{testEnvSecret, testCredSecret, "API_KEY", "api.example.com"} {
			if strings.Contains(b, secret) {
				t.Errorf("%s holds %q in clear", path, secret)
			}
		}
	}
	for _, root := range []string{filepath.Join(d.state, "hibernated"), filepath.Join(d.state, "hibernate-key"), filepath.Join(d.snaps, "sandboxes")} {
		err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fi, err := e.Info()
			if err != nil {
				return err
			}
			want := fs.FileMode(0o600)
			if e.IsDir() {
				want = 0o700
			}
			if fi.Mode().Perm() != want {
				t.Errorf("%s has mode %v, want %v", p, fi.Mode().Perm(), want)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// File names under the state directory never come from outside it.
func TestRecordIDs(t *testing.T) {
	for id, ok := range map[string]bool{"sb-1aZ": true, "": false, ".": false, "../x": false, "a/b": false, "a.rec": false, strings.Repeat("a", 65): false} {
		if validRecordID(id) != ok {
			t.Errorf("validRecordID(%q) = %v", id, !ok)
		}
	}
}

var _ runtime.Runtime = (*hookRuntime)(nil)

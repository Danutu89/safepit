package runtime

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// Create restores a template snapshot instead of booting, when there is one.
//
// The snapshot is of a VM that the node starts for this alone, from the same
// kernel and rootfs, and that never belongs to anyone: it is told no
// environment, token or CA, and its agent refuses commands, files and previews
// (guest.Config.Locked). A sandbox restored from it is an exact copy, random
// generator included, until the runtime gives it an identity: its own hostname,
// environment, CA, clock and fresh entropy. Only then does its agent accept
// anything else, and only then does Create return.
//
// Snapshots are a cache, in <DataDir>/.templates. What they depend on is in
// their name, so a new kernel, rootfs, Firecracker or size gets a new one. They
// are made in the background, one at a time, for the default size when the node
// starts and for another one once a sandbox of that size has booted. Until then,
// and whenever a restore fails, Create boots the sandbox.
//
// What a snapshot costs is the memory in use after a boot, not what the VM is
// configured with: its file has holes for the rest.

const (
	warmDirName = ".templates"
	// maxWarm templates are kept, each with a rootfs and the memory in use after
	// a boot. The one unused for longest goes first.
	maxWarm = 8
	// maxWarmMemory in use after the boot: every create waits until all of it is
	// copied, and above this a boot is no slower.
	maxWarmMemory = 1 << 30
	// warmSpareDisk is left free on the machine's disk next to a new snapshot, for
	// the sandboxes.
	warmSpareDisk = 4 << 30
	// maxWarmFailures of a template end the attempts, until the node restarts.
	maxWarmFailures = 2
	warmBuildLimit  = 2 * time.Minute
	identityTimeout = 30 * time.Second
)

type fcWarm struct {
	mu        sync.Mutex
	templates map[string]*fcTemplate
	building  bool
	closed    bool
	stop      context.CancelFunc // of the build that runs
	builds    sync.WaitGroup
	kernel    string // of the host
	maxMemory int64  // maxWarmMemory, except in tests
	room      func() (Room, error)

	// disks.go
	created   chan struct{} // a create was here
	lastSeen  atomic.Int64  // when, in Unix nanoseconds
	stopDisks context.CancelFunc
	diskLoop  sync.WaitGroup
	pause     time.Duration
	opened    time.Time
	boot      string // of the host, disks.go
	disks     int    // made since

	// shared.go
	hostCPU    string // its features, not only its model
	hostBuild  string // of its kernel
	sums       fileSums
	looked     atomic.Int32 // how many looks at the store have ended
	offers     sync.WaitGroup
	offerTurn  sync.Mutex      // one upload at a time
	offerStop  context.Context // ends when the node does
	stopOffers context.CancelFunc
	offerPause time.Duration
}

// fcTemplate is what is known about one key. Guarded by fcWarm.mu.
type fcTemplate struct {
	ready    bool
	users    int // creates that are reading it
	used     time.Time
	asked    int
	failures int
	waiting  bool      // for room on the machine, which was logged
	disks    []string  // ready ones, disks.go
	shape    *Spec     // what it is for; nil until this node was asked for it
	offered  time.Time // when it was last offered to the other nodes, shared.go
	settled  bool      // it need not be offered again
}

func (f *Firecracker) warmDir() string { return filepath.Join(f.DataDir, warmDirName) }

// warmKey names the snapshot for a spec: first what is asked for, then a hash of
// all it was made from. A snapshot restores only on what made it.
func (f *Firecracker) warmKey(spec Spec) (string, error) {
	asked := fmt.Sprintf("%q %d %d %d", templateName(spec), effectiveVCPUs(spec), effectiveMemoryMiB(spec), effectiveDiskMiB(spec))
	from := fmt.Sprintf("1 %s %q %q %q %q %t", asked, f.FirecrackerVersion, f.CPUTemplate, f.HostCPU, f.warm.kernel, f.Jailer != "")
	for _, p := range []string{f.KernelPath, filepath.Join(f.TemplatesDir, templateName(spec), "rootfs.ext4"), f.Binary} {
		st, err := os.Stat(p)
		if err != nil {
			return "", err
		}
		from += fmt.Sprintf(" %d %d %d", st.Size(), st.ModTime().UnixNano(), inode(st))
	}
	drive, err := json.Marshal(f.rootDrive(f.layout("template")))
	if err != nil {
		return "", err
	}
	from += " " + f.bootArgs("", f.inits.of(f.templateRootfs(spec)), true) + " " + string(drive)
	if b := f.balloon(); b != nil {
		from += fmt.Sprintf(" %+v", b)
	}
	if f.volumeSlots() > 0 {
		from += fmt.Sprintf(" %d volumes", f.volumeSlots())
	}
	if s := f.liveShape(spec); s != "" {
		from += " " + s
	}
	if s := f.toolchainID(spec); s != "" {
		from += " toolchain " + s
	}
	if p := f.cpuProfile(); p != nil {
		from += " " + p.name + " " + shortHash(string(p.config))
	}
	return shortHash(asked) + "-" + shortHash(from), nil
}

func shortHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:10])
}

// openWarm takes over the snapshots of the previous node. A process that hands
// over makes none any more by then.
func (f *Firecracker) openWarm() error {
	f.warm.kernel, f.warm.boot, f.warm.opened = hostKernel(), hostBoot(), time.Now()
	f.warm.templates = map[string]*fcTemplate{}
	f.warm.maxMemory = cmp.Or(f.warm.maxMemory, maxWarmMemory)
	if f.warm.room == nil {
		f.warm.room = f.Room
	}
	if err := os.MkdirAll(f.warmDir(), 0o700); err != nil {
		return fmt.Errorf("runtime/firecracker: template snapshots: %w", err)
	}
	entries, err := os.ReadDir(f.warmDir())
	if err != nil {
		return fmt.Errorf("runtime/firecracker: template snapshots: %w", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") || !e.IsDir() { // cut short
			if err := os.RemoveAll(filepath.Join(f.warmDir(), e.Name())); err != nil {
				return fmt.Errorf("runtime/firecracker: template snapshots: %w", err)
			}
			continue
		}
		dir := filepath.Join(f.warmDir(), e.Name())
		sizes, err := checkWarm(dir)
		if err != nil {
			slog.Warn("a damaged template snapshot is removed", "dir", dir, "err", err)
			if err := os.RemoveAll(dir); err != nil {
				return fmt.Errorf("runtime/firecracker: template snapshots: %w", err)
			}
			continue
		}
		t := &fcTemplate{ready: true, disks: readDisks(dir, f.warm.boot, sizes["rootfs.ext4"])}
		if info, err := e.Info(); err == nil {
			t.used = info.ModTime()
		}
		f.warm.templates[e.Name()] = t
	}
	f.TemplateSnapshots = true
	return nil
}

// startWarm makes disks and snapshots for the sandboxes to come.
func (f *Firecracker) startWarm() {
	f.openShare()
	f.openDisks()
	if key, err := f.warmKey(Spec{}); err == nil { // else there is no base template
		f.buildWarm(key, Spec{})
	}
}

// closeWarm ends the build that runs, and there will be no other.
func (f *Firecracker) closeWarm() {
	f.warm.mu.Lock()
	f.warm.closed = true
	if f.warm.stop != nil {
		f.warm.stop()
	}
	if f.warm.stopDisks != nil {
		f.warm.stopDisks()
	}
	if f.warm.stopOffers != nil {
		f.warm.stopOffers()
	}
	f.warm.mu.Unlock()
	f.warm.builds.Wait()
	f.warm.offers.Wait()
	f.warm.diskLoop.Wait()
}

// useWarm returns the snapshot for a spec, or nil. The caller has to release it.
func (f *Firecracker) useWarm(spec Spec) (dir string, release func(failed bool)) {
	if !f.TemplateSnapshots {
		return "", nil
	}
	key, err := f.warmKey(spec)
	if err != nil {
		return "", nil // Create says what is missing
	}
	w := &f.warm
	w.mu.Lock()
	t := w.templates[key]
	if t == nil {
		t = &fcTemplate{}
		// Sizes are the clients' to choose: what is only counted stays bounded.
		if len(w.templates) < 1000 {
			w.templates[key] = t
		}
	}
	t.asked++
	t.used = time.Now()
	shape := spec.shape()
	t.shape = &shape
	if !t.ready {
		w.mu.Unlock()
		return "", nil
	}
	t.users++
	f.offerWarm(key, t)
	w.mu.Unlock()
	w.sawCreate()
	return filepath.Join(f.warmDir(), key), func(failed bool) {
		w.sawCreate()
		w.mu.Lock()
		defer w.mu.Unlock()
		t.users--
		if failed && t.ready {
			t.ready, t.disks = false, nil
			t.failures++
			// Those that are reading it have its files open or linked.
			_ = removeWarm(filepath.Join(f.warmDir(), key))
		}
	}
}

// wantWarm has the snapshot made that a create did not find, now that its sandbox
// has booted. The first request for a size is enough while fewer than maxWarm are
// kept. Then a second one is needed: sizes are the clients' to choose, and one
// that comes once must not replace a snapshot that others use.
func (f *Firecracker) wantWarm(spec Spec) {
	if !f.TemplateSnapshots {
		return
	}
	key, err := f.warmKey(spec)
	if err != nil {
		return
	}
	w := &f.warm
	w.mu.Lock()
	kept := 0
	for _, t := range w.templates {
		if t.ready {
			kept++
		}
	}
	t := w.templates[key]
	want := t != nil && (kept < maxWarm || t.asked > 1)
	w.mu.Unlock()
	if want {
		f.buildWarm(key, spec)
	}
}

// buildWarm makes a snapshot in the background, unless one is being made.
func (f *Firecracker) buildWarm(key string, spec Spec) {
	w := &f.warm
	w.mu.Lock()
	defer w.mu.Unlock()
	t := w.templates[key]
	if t == nil {
		t = &fcTemplate{}
		w.templates[key] = t
	}
	if t.shape == nil {
		shape := spec.shape()
		t.shape = &shape
	}
	f.offerWarm(key, t) // when the previous node made it
	if w.building || w.closed || t.ready || t.failures >= maxWarmFailures {
		return
	}
	// One from the store that did not work is not tried twice.
	share := t.failures == 0
	w.building = true
	ctx, cancel := context.WithTimeout(context.Background(), warmBuildLimit)
	w.stop = cancel
	w.builds.Add(1)
	go func() {
		defer w.builds.Done()
		defer cancel()
		start := time.Now()
		taken, err := f.getWarm(ctx, key, spec, share)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.building, w.stop = false, nil
		switch {
		case err == nil:
			t.ready, t.used = true, time.Now()
			w.sawCreate()
			t.settled, t.offered = taken, time.Time{}
			f.evictWarm(key)
			slog.InfoContext(ctx, "template snapshot ready", "template", templateName(spec), "vcpus", effectiveVCPUs(spec),
				"memory_mib", effectiveMemoryMiB(spec), "took", time.Since(start).Round(time.Millisecond), "from_store", taken)
			f.offerWarm(key, t)
		case w.closed:
		case errors.Is(err, errNoRoom): // there may be, the next time
			if !t.waiting {
				t.waiting = true
				slog.WarnContext(ctx, "no template snapshot for now: sandboxes boot instead", "template", templateName(spec),
					"memory_mib", effectiveMemoryMiB(spec), "err", err)
			}
		default:
			t.failures++
			if se := (*guest.StatusError)(nil); errors.As(err, &se) && se.Code == http.StatusNotFound {
				t.failures = maxWarmFailures
				err = errors.New("its guest-agent is older than this node: rebuild the rootfs")
			}
			if errors.Is(err, errMuchMemory) { // and will be again
				t.failures = maxWarmFailures
			}
			slog.WarnContext(ctx, "no template snapshot: sandboxes boot instead", "template", templateName(spec), "err", err)
		}
	}()
}

// evictWarm removes what a new snapshot replaces and what is over the limit.
// Caller holds warm.mu.
func (f *Firecracker) evictWarm(added string) {
	asked, _, _ := strings.Cut(added, "-")
	var old []string
	ready := 0
	for key, t := range f.warm.templates {
		if !t.ready {
			continue
		}
		ready++
		if key != added && t.users == 0 {
			old = append(old, key)
		}
	}
	slices.SortFunc(old, func(a, b string) int {
		return f.warm.templates[a].used.Compare(f.warm.templates[b].used)
	})
	for _, key := range old {
		if ready <= maxWarm && !strings.HasPrefix(key, asked+"-") {
			continue
		}
		if err := removeWarm(filepath.Join(f.warmDir(), key)); err != nil {
			slog.Warn("old template snapshot not removed", "err", err)
		}
		f.warm.templates[key].ready = false
		delete(f.warm.templates, key)
		ready--
	}
}

// removeWarm removes a snapshot. The disk loop may be making a file in it: under
// another name it gets no new ones, but the one being created during the rename
// can still appear after its directory was emptied, so that is done twice. The
// next node removes what is left.
func removeWarm(dir string) error {
	tmp := dir + ".tmp"
	if err := cmp.Or(os.RemoveAll(tmp), os.Rename(dir, tmp)); err != nil {
		return err
	}
	if os.RemoveAll(tmp) == nil {
		return nil
	}
	return os.RemoveAll(tmp)
}

var (
	errNoRoom     = errors.New("too little room on this machine")
	errMuchMemory = errors.New("too much memory in use after the boot")
)

// warmMemory is about what the VM of a snapshot has in use: a page of the kernel's
// for every 64 it manages, and what the kernel, the agent and their files take.
func warmMemory(spec Spec) int64 {
	return min(spec.MemoryBytes(), 256<<20+spec.MemoryBytes()/64)
}

// roomForWarm returns errNoRoom unless the machine can spare what making a
// snapshot takes. Its VM is on top of what the node counts, and the sandboxes that
// run may still grow, so it gets at most half of the free memory. Its disk and
// memory are there twice until it is gone: in its directory and in the snapshot.
func (f *Firecracker) roomForWarm(spec Spec) error {
	room, err := f.warm.room()
	if err != nil {
		return err
	}
	mem := warmMemory(spec)
	if room.MemoryBytes >= 0 && room.MemoryBytes < 2*mem {
		return fmt.Errorf("%w: %d MiB of memory are free, it takes %d", errNoRoom, room.MemoryBytes>>20, 2*mem>>20)
	}
	files := mem
	if !snapshot.HasReflinks(f.warmDir()) {
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(f.TemplatesDir, templateName(spec), "rootfs.ext4"), &st); err != nil {
			return err
		}
		files += st.Blocks * 512
	}
	if need := 2*files + warmSpareDisk; room.DiskBytes < need {
		return fmt.Errorf("%w: %d MiB of disk are free, it takes %d", errNoRoom, room.DiskBytes>>20, need>>20)
	}
	return nil
}

// makeWarm boots a VM that belongs to nobody and keeps its snapshot in dir, as
// seal puts it there (sealWarm).
func (f *Firecracker) makeWarm(ctx context.Context, dir string, spec Spec, seal func(tmp, dir string) error) (err error) {
	if err := f.roomForWarm(spec); err != nil {
		return err
	}
	tmp := dir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(tmp))
		}
	}()
	if spec, err = templateSpec(spec); err != nil {
		return err
	}
	if _, err := f.boot(ctx, spec, true); err != nil {
		return err
	}
	in, api, err := f.apiFor(spec.ID)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.remove(in.layout, spec.ID, in.proc)) }()
	// The key says which CPU the guest finds. When the profile was refused since,
	// that is another one, and the next snapshot has another key.
	if now, err := f.warmKey(spec); f.PortableCPU != nil && (err != nil || filepath.Base(dir) != now) {
		return cmp.Or(err, errCPUProfile)
	}
	agent, done := f.agent(spec.ID)
	defer done()
	if err := agent.PrepareTemplate(ctx); err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	if err := f.setVMState(ctx, api, "Paused"); err != nil {
		return err
	}
	l := in.layout
	f.roomForMemoryFile(in)
	if err := f.writeSnapshot(ctx, in, api, false); err != nil {
		return err
	}
	var mem unix.Stat_t
	if err := unix.Lstat(l.hostPath("snap.mem"), &mem); err != nil {
		return err
	}
	if used := mem.Blocks * 512; used > f.warm.maxMemory {
		return fmt.Errorf("%w: %d MiB, at most %d are copied for every sandbox", errMuchMemory, used>>20, f.warm.maxMemory>>20)
	}
	for _, name := range warmFiles {
		if err := keepFile(l.hostPath(name), filepath.Join(tmp, name)); err != nil {
			return err
		}
	}
	return seal(tmp, dir)
}

// templateSpec is a VM like that of spec which belongs to nobody. It has only the
// shape: no environment and no CA, whoever asked.
func templateSpec(spec Spec) (Spec, error) {
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return Spec{}, err
	}
	spec = spec.shape()
	spec.ID = "template-" + hex.EncodeToString(suffix[:])
	return spec, nil
}

// warmFiles are what a sandbox is restored from. warmSizes says how large each
// of them is, and is written after all of them.
var warmFiles = []string{"snap.state", "snap.mem", "rootfs.ext4"}

const warmSizes = "sizes.json"

// sealWarm gives a snapshot its name once all of it is on the machine's disk. A
// crash leaves the whole of it, or something that openWarm removes.
func sealWarm(tmp, dir string) error {
	sizes := map[string]int64{}
	for _, name := range warmFiles {
		st, err := os.Stat(filepath.Join(tmp, name))
		if err != nil {
			return err
		}
		sizes[name] = st.Size()
	}
	b, err := json.Marshal(sizes)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(filepath.Join(tmp, warmSizes), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o400)
	if err != nil {
		return err
	}
	_, err = out.Write(b)
	if err := errors.Join(cmp.Or(err, out.Sync()), out.Close()); err != nil {
		return err
	}
	return cmp.Or(syncDir(tmp), os.Rename(tmp, dir), syncDir(filepath.Dir(dir)))
}

// checkWarm returns the sizes of a snapshot's files, if they are what the node
// that made it wrote.
func checkWarm(dir string) (sizes map[string]int64, err error) {
	b, err := os.ReadFile(filepath.Join(dir, warmSizes))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &sizes); err != nil {
		return nil, fmt.Errorf("%s: %w", warmSizes, err)
	}
	for _, name := range warmFiles {
		st, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		if want, ok := sizes[name]; !ok || !st.Mode().IsRegular() || st.Size() != want {
			return nil, fmt.Errorf("%s has %d bytes, want %d", name, st.Size(), want)
		}
	}
	return sizes, nil
}

// syncDir puts the names in a directory on the machine's disk.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// keepFile copies a file of the VM without its zero pages, onto the machine's
// disk.
func keepFile(src, dst string) error {
	in, err := openRegular(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o400)
	if err != nil {
		return err
	}
	_, err = snapshot.CopyFile(out, in)
	return errors.Join(cmp.Or(err, out.Sync()), out.Close())
}

// createWarm makes a sandbox from a template snapshot.
func (f *Firecracker) createWarm(ctx context.Context, spec Spec, dir string) (*Instance, error) {
	inst, err := f.restoreTemplate(ctx, spec, dir, func(ctx context.Context) error { return f.identify(ctx, spec) })
	if err != nil {
		return nil, err
	}
	inst.GuestTold = true
	return inst, nil
}

// restoreTemplate restores a VM from a template snapshot. last ends it, once the
// guest answers: until it gets an identity, the VM is nobody's.
func (f *Firecracker) restoreTemplate(ctx context.Context, spec Spec, dir string, last func(context.Context) error) (*Instance, error) {
	// The disk is copied while the VMM starts and loads the rest.
	var disk chan error
	defer func() {
		if disk != nil {
			<-disk
		}
	}()
	prepare := func(l fcLayout) error {
		for _, name := range []string{"snap.state", "snap.mem"} {
			if err := f.stageBlob(filepath.Join(dir, name), l, spec.ID, name); err != nil {
				return fmt.Errorf("runtime/firecracker: template snapshot: %w", err)
			}
		}
		if err := f.sameToolchain(l, spec, filepath.Base(dir)); err != nil {
			return err
		}
		if f.takeDisk(dir, l.hostPath("rootfs.ext4")) {
			return f.giveToVMM(l, spec.ID, "rootfs.ext4")
		}
		in, err := os.Open(filepath.Join(dir, "rootfs.ext4"))
		if err != nil {
			return fmt.Errorf("runtime/firecracker: template snapshot: %w", err)
		}
		out, err := f.newFile(l, spec.ID, "rootfs.ext4", in)
		if err != nil {
			in.Close()
			return fmt.Errorf("runtime/firecracker: template snapshot: %w", err)
		}
		disk = make(chan error, 1)
		go func() {
			defer close(disk)
			defer in.Close()
			_, err := snapshot.CopyFile(out, in)
			disk <- errors.Join(err, out.Close())
		}()
		return nil
	}
	configure, loaded := f.restoring(nil, func() error {
		if disk == nil {
			return nil
		}
		if err := <-disk; err != nil {
			return fmt.Errorf("runtime/firecracker: rootfs copy: %w", err)
		}
		return nil
	})
	defer loaded()
	return f.launch(ctx, spec, prepare, configure, func(ctx context.Context) error {
		if err := f.waitGuest(ctx, spec.ID); err != nil {
			return err
		}
		loaded()
		return last(ctx)
	})
}

// newFile makes a file of a sandbox, as large as src and empty, so that the VMM
// can open it before it is copied.
func (f *Firecracker) newFile(l fcLayout, id, name string, src *os.File) (*os.File, error) {
	st, err := src.Stat()
	if err != nil {
		return nil, err
	}
	return f.newSized(l, id, name, st.Size())
}

// newSized is newFile for a size that is known.
func (f *Firecracker) newSized(l fcLayout, id, name string, size int64) (*os.File, error) {
	out, err := os.OpenFile(l.hostPath(name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := cmp.Or(out.Truncate(size), f.giveToVMM(l, id, name)); err != nil {
		out.Close()
		return nil, err
	}
	return out, nil
}

// identify makes a copy of the template's VM a sandbox of its own.
func (f *Firecracker) identify(ctx context.Context, spec Spec) error {
	entropy := make([]byte, 64)
	if _, err := rand.Read(entropy); err != nil {
		return fmt.Errorf("runtime/firecracker: identity: %w", err)
	}
	env := maps.Clone(spec.Env)
	if env == nil {
		env = map[string]string{}
	}
	env["SAFEPIT_SANDBOX_ID"] = spec.guestName()
	ctx, cancel := context.WithTimeout(ctx, identityTimeout)
	defer cancel()
	agent, done := f.agent(spec.ID)
	defer done()
	if err := agent.Identify(ctx, proto.IdentityRequest{
		Hostname: spec.guestName(), UnixNano: time.Now().UnixNano(), Entropy: entropy, Env: env, CA: spec.CACert,
		HoldStart: spec.HoldStart,
	}); err != nil {
		return fmt.Errorf("runtime/firecracker: identity: %w", err)
	}
	return nil
}

// agent is a client for a guest's control API.
func (f *Firecracker) agent(id string) (c *guest.Client, done func()) {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return f.Dial(ctx, id, proto.VsockControlPort)
	}}
	return &guest.Client{Base: "http://guest", HTTP: &http.Client{Transport: tr}}, tr.CloseIdleConnections
}

// createFromTemplate is createWarm for a sandbox that boots when that fails. The
// node already listens on the egress socket in its directory, which goes away
// with a failed attempt: a second name keeps it.
func (f *Firecracker) createFromTemplate(ctx context.Context, spec Spec, dir string, release func(failed bool)) (*Instance, error) {
	l := f.layout(spec.ID)
	sock, aside := l.hostPath("v.sock_10001"), filepath.Join(filepath.Dir(l.sandboxDir), ".egress-"+spec.ID)
	_ = os.Remove(aside)
	hasSock := false
	if err := os.Link(sock, aside); err == nil {
		hasSock = true
		defer os.Remove(aside)
	} else if !errors.Is(err, os.ErrNotExist) {
		release(false)
		return f.boot(ctx, spec, false)
	}
	inst, err := f.createWarm(ctx, spec, dir)
	if err == nil {
		release(false)
		inst.Path = "template-snapshot"
		return inst, nil
	}
	f.mu.Lock()
	_, there := f.slots[spec.ID]
	f.mu.Unlock()
	if there || ctx.Err() != nil {
		release(false)
		return nil, err
	}
	if hasSock {
		if mvErr := cmp.Or(os.MkdirAll(l.dir, 0o700), os.Rename(aside, sock)); mvErr != nil {
			release(false)
			return nil, errors.Join(err, mvErr, os.RemoveAll(l.sandboxDir))
		}
	}
	inst, bootErr := f.boot(ctx, spec, false)
	// A machine where nothing starts says nothing about the snapshot.
	release(bootErr == nil)
	if bootErr != nil {
		return nil, bootErr
	}
	slog.WarnContext(ctx, "a sandbox booted because its template snapshot did not restore", "sandbox", spec.ID, "err", err)
	return inst, nil
}

func hostKernel() string {
	b, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return strings.TrimSpace(string(b)) + " " + goruntime.GOARCH
}

// hostBoot is different after every start of the machine.
func hostBoot() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil && goruntime.GOOS == "linux" {
		b = make([]byte, 16)
		rand.Read(b)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:6])
}

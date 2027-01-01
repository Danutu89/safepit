package runtime

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// Shared template snapshots.
//
// A new node has no template snapshot, so its first sandboxes boot. With
// Options.Share it looks for one in the S3 store, and one that has the key to
// sign them puts there what it made. internal/snapshot/templates.go has the
// format, and why only a signature makes such a snapshot good.
//
// The store may be slow, empty or wrong, and nobody waits for it:
//
//   - A create never does. It takes what is in .templates or boots, as ever.
//   - The node makes its own snapshot at once, as without a store, while it looks
//     for one there. The first that is ready is kept and ends the other. So the
//     store can bring a snapshot sooner but not keep one away.
//   - What was taken is restored once, into a VM that is thrown away, before a
//     create sees it: a snapshot that doesn't run here costs no sandbox a try.
//
// A snapshot restores only on what made it. The key inside one node may use the
// times of its files for that; between nodes everything is compared by content
// (sharedKey), and what a node can't be sure of counts as different.

// TemplateShare says how a node shares template snapshots.
type TemplateShare struct {
	Store *snapshot.S3
	// Sign is the key of a node that publishes what it makes; nil publishes
	// nothing. Whoever has it can put a program in every sandbox of the nodes
	// that trust it.
	Sign ed25519.PrivateKey
	// Trust are the keys whose snapshots the node takes, besides its own.
	Trust []ed25519.PublicKey
}

func (s *TemplateShare) trusted() []ed25519.PublicKey {
	keys := slices.Clone(s.Trust)
	if s.Sign != nil {
		keys = append(keys, s.Sign.Public().(ed25519.PublicKey))
	}
	return keys
}

const (
	// takenMark is an empty file next to a snapshot from the store. The node
	// never publishes it: its signature is for what it made itself.
	takenMark = "taken"
	// maxVMState bounds the state of the devices and vCPUs, a few hundred KiB.
	maxVMState = 64 << 20
	// offerLimit ends an upload, offerRetry is when it is tried again, and
	// offerWait is how long it waits at most for a pause between creates.
	offerLimit = 10 * time.Minute
	offerRetry = 10 * time.Minute
	offerWait  = time.Minute
	// offerPause without a create comes before an upload.
	offerPause = 2 * time.Second
	markLimit  = 10 * time.Second
)

var errOtherSnapshot = errors.New("another snapshot was ready first")

func (f *Firecracker) openShare() {
	if f.Share == nil {
		return
	}
	w := &f.warm
	info, _ := os.ReadFile("/proc/cpuinfo")
	w.hostCPU = cmp.Or(w.hostCPU, cpuDetails(string(info)))
	build, _ := os.ReadFile("/proc/version")
	w.hostBuild = cmp.Or(w.hostBuild, strings.TrimSpace(string(build)))
	w.offerPause = cmp.Or(w.offerPause, offerPause)
	w.offerStop, w.stopOffers = context.WithCancel(context.Background())
}

// getWarm puts a snapshot in place: the node's own or, with share, that of the
// store if it is ready first.
func (f *Firecracker) getWarm(ctx context.Context, key string, spec Spec, share bool) (taken bool, err error) {
	dir := filepath.Join(f.warmDir(), key)
	if f.Share == nil || !share {
		return false, f.makeWarm(ctx, dir, spec, sealWarm)
	}
	making, stopMaking := context.WithCancel(ctx)
	defer stopMaking()
	taking, stopTaking := context.WithCancel(ctx)
	defer stopTaking()
	var mu sync.Mutex
	over := false
	// first is sealWarm for the first who comes.
	first := func(fromStore bool) func(tmp, dir string) error {
		return func(tmp, dir string) error {
			mu.Lock()
			defer mu.Unlock()
			if over {
				return errOtherSnapshot
			}
			if err := sealWarm(tmp, dir); err != nil {
				return err
			}
			if over, taken = true, fromStore; taken {
				stopMaking()
			}
			return nil
		}
	}
	f.warm.builds.Add(1) // one is counted already: the caller's
	go func() {
		defer f.warm.builds.Done()
		defer f.warm.looked.Add(1)
		start := time.Now()
		err := f.takeWarm(taking, key, spec, first(true))
		switch {
		case err == nil, taking.Err() != nil, errors.Is(err, errOtherSnapshot):
		case errors.Is(err, snapshot.ErrNotFound):
			slog.DebugContext(ctx, "no template snapshot like this in the store", "template", templateName(spec))
		default:
			slog.WarnContext(ctx, "a template snapshot from the store is not used: this node makes its own", "template", templateName(spec),
				"after", time.Since(start).Round(time.Millisecond), "err", err)
		}
	}()
	err = f.makeWarm(making, dir, spec, first(false))
	mu.Lock()
	defer mu.Unlock()
	over = true
	if taken {
		return true, nil
	}
	return false, err
}

// takeWarm puts the snapshot of the store in place, if there is one for exactly
// this node.
func (f *Firecracker) takeWarm(ctx context.Context, key string, spec Spec, seal func(tmp, dir string) error) (err error) {
	made, err := f.sharedKey(ctx, spec)
	if err != nil {
		return err
	}
	t, err := f.Share.Store.FindTemplate(ctx, f.Share.trusted(), made)
	if err != nil {
		return err
	}
	if err := f.fitsWarm(spec, t); err != nil {
		return err
	}
	dir := filepath.Join(f.warmDir(), key)
	tmp, err := os.MkdirTemp(f.warmDir(), key+".*.tmp") // openWarm removes it after a crash
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(tmp))
		}
	}()
	f.Share.Store.HintBase(f.templateRootfs(spec))
	for _, name := range warmFiles {
		if err := fetchWarm(ctx, t, name, filepath.Join(tmp, name)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, takenMark), nil, 0o400); err != nil {
		return err
	}
	if err := f.tryWarm(ctx, tmp, spec); err != nil {
		return fmt.Errorf("it does not run here: %w", err)
	}
	// The files that were hashed are still those of the key.
	if now, err := f.warmKey(spec); err != nil || now != key {
		return cmp.Or(err, errors.New("the template, the kernel or Firecracker changed meanwhile"))
	}
	if err := seal(tmp, dir); err != nil {
		return err
	}
	mark, cancel := context.WithTimeout(f.warm.offerStop, markLimit)
	defer cancel()
	if err := t.MarkUsed(mark); err != nil {
		slog.DebugContext(ctx, "the template snapshot in the store was not marked as used", "err", err)
	}
	return nil
}

// fitsWarm refuses a snapshot of other files or sizes than a VM like spec has, or
// one this machine has no room for. Nothing big was downloaded yet.
func (f *Firecracker) fitsWarm(spec Spec, t *snapshot.SharedTemplate) error {
	names, want := slices.Sorted(slices.Values(t.Names())), slices.Sorted(slices.Values(warmFiles))
	if !slices.Equal(names, want) {
		return fmt.Errorf("it has the files %q, want %q", names, want)
	}
	image, err := os.Stat(f.templateRootfs(spec))
	if err != nil {
		return err
	}
	state, _ := t.Size("snap.state")
	mem, memData := t.Size("snap.mem")
	disk, diskData := t.Size("rootfs.ext4")
	switch wantDisk := max(int64(effectiveDiskMiB(spec))<<20, image.Size()); {
	case state > maxVMState:
		return fmt.Errorf("its state has %d bytes", state)
	case mem > int64(effectiveMemoryMiB(spec))<<20:
		return fmt.Errorf("its memory has %d bytes, the VM %d MiB", mem, effectiveMemoryMiB(spec))
	case memData > f.warm.maxMemory:
		return fmt.Errorf("%w: up to %d MiB", errMuchMemory, memData>>20)
	case disk != wantDisk:
		return fmt.Errorf("its disk has %d bytes, want %d", disk, wantDisk)
	}
	if err := f.roomForWarm(spec); err != nil {
		return err
	}
	room, err := f.warm.room()
	if err != nil {
		return err
	}
	// The VM that tries it has a copy of the disk.
	if need := state + memData + 2*diskData + warmSpareDisk; room.DiskBytes < need {
		return fmt.Errorf("%w: %d MiB of disk are free, it takes %d", errNoRoom, room.DiskBytes>>20, need>>20)
	}
	return nil
}

func fetchWarm(ctx context.Context, t *snapshot.SharedTemplate, name, dst string) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o400)
	if err != nil {
		return err
	}
	return errors.Join(cmp.Or(t.Fetch(ctx, name, out), out.Sync()), out.Close())
}

// tryWarm restores a snapshot into a VM that belongs to nobody. Its agent has to
// answer and to be locked, as every sandbox made from it starts.
func (f *Firecracker) tryWarm(ctx context.Context, dir string, spec Spec) error {
	if err := f.roomForWarm(spec); err != nil { // the node boots a VM too
		return err
	}
	spec, err := templateSpec(spec)
	if err != nil {
		return err
	}
	_, err = f.restoreTemplate(ctx, spec, dir, func(ctx context.Context) error {
		agent, done := f.agent(spec.ID)
		defer done()
		return agent.PrepareTemplate(ctx) // refused unless it is locked
	})
	if err != nil {
		return err
	}
	in, err := f.get(spec.ID)
	if err != nil {
		return err
	}
	return f.remove(in.layout, spec.ID, in.proc)
}

// offerWarm publishes a snapshot this node made, in the background, when it has
// the key for it. Caller holds warm.mu.
func (f *Firecracker) offerWarm(key string, t *fcTemplate) {
	w := &f.warm
	if f.Share == nil || f.Share.Sign == nil || w.closed || !t.ready || t.settled || t.shape == nil ||
		!t.offered.IsZero() && time.Since(t.offered) < offerRetry {
		return
	}
	t.offered = time.Now()
	spec := *t.shape
	w.offers.Add(1)
	go func() {
		defer w.offers.Done()
		w.offerTurn.Lock()
		defer w.offerTurn.Unlock()
		ctx, cancel := context.WithTimeout(w.offerStop, offerLimit)
		defer cancel()
		start := time.Now()
		published, sent, err := f.publishWarm(ctx, key, spec)
		if err != nil {
			if w.offerStop.Err() == nil {
				slog.WarnContext(ctx, "a template snapshot was not published", "template", templateName(spec), "err", err)
			}
			return
		}
		w.mu.Lock()
		t.settled = true
		w.mu.Unlock()
		if published {
			slog.InfoContext(ctx, "template snapshot published", "template", templateName(spec), "vcpus", effectiveVCPUs(spec),
				"memory_mib", effectiveMemoryMiB(spec), "sent_mib", sent>>20, "took", time.Since(start).Round(time.Millisecond))
		}
	}()
}

func (f *Firecracker) publishWarm(ctx context.Context, key string, spec Spec) (published bool, sent int64, err error) {
	// All files of one snapshot, also when another takes its place: the open
	// directory stays the same one.
	root, err := os.OpenRoot(filepath.Join(f.warmDir(), key))
	if err != nil {
		return false, 0, err
	}
	defer root.Close()
	if _, err := root.Lstat(takenMark); !errors.Is(err, os.ErrNotExist) {
		return false, 0, err // not made here
	}
	var files []snapshot.TemplateFile
	for _, name := range warmFiles {
		fh, err := root.Open(name)
		if err != nil {
			return false, 0, err
		}
		defer fh.Close()
		file := snapshot.TemplateFile{Name: name, File: fh}
		if name == "rootfs.ext4" {
			file.Base = f.templateRootfs(spec)
		}
		files = append(files, file)
	}
	// Hashing and packing take a few seconds of CPU.
	for until := time.Now().Add(offerWait); time.Now().Before(until); {
		left := f.warm.offerPause - time.Since(time.Unix(0, f.warm.lastSeen.Load()))
		if left <= 0 {
			break
		}
		if err := sleep(ctx, left); err != nil {
			return false, 0, err
		}
	}
	made, err := f.sharedKey(ctx, spec)
	if err != nil {
		return false, 0, err
	}
	if now, err := f.warmKey(spec); err != nil || now != key {
		return false, 0, cmp.Or(err, errors.New("the template, the kernel or Firecracker changed since it was made"))
	}
	return f.Share.Store.PublishTemplate(ctx, f.Share.Sign, f.Share.Trust, made, files)
}

// madeFrom is all that a template snapshot depends on, as other nodes can compare
// it. The guest agent is in the image.
type madeFrom struct {
	Format          int // of the files, and of what the node expects of the VM
	Arch            string
	Firecracker     string
	FirecrackerHash string
	KernelHash      string
	ImageHash       string
	HostKernel      string // /proc/version: its name and build
	CPUTemplate     string
	HostCPU         string
	HostCPUFeatures string
	CPUProfile      string `json:",omitempty"` // and a hash of what is in it
	VCPUs           int
	MemoryMiB       int
	DiskMiB         int
	BootArgs        string
	HugePages       string
	Drive           fcDrive
	Balloon         any
	Jailer          bool
	Volumes         int    `json:",omitempty"`
	Live            string `json:",omitempty"` // resize_live.go
	ToolchainHash   string `json:",omitempty"` // pmem.go
}

// sharedFormat changes when snapshots of before must not be taken any more.
const sharedFormat = 1

// sharedKey describes the snapshot for a spec so that two nodes say the same only
// if either can restore what the other made. The first time it reads the kernel,
// the image and Firecracker.
func (f *Firecracker) sharedKey(ctx context.Context, spec Spec) (string, error) {
	w := &f.warm
	if f.FirecrackerVersion == "" || w.hostBuild == "" || f.CPUTemplateName() == "" || w.hostCPU == "" {
		return "", errors.New("this node can't say what its template snapshots depend on: the version of Firecracker, the host kernel or the CPU is not known")
	}
	m := madeFrom{
		Format: sharedFormat, Arch: goruntime.GOARCH, Firecracker: f.FirecrackerVersion, HostKernel: w.hostBuild,
		CPUTemplate: f.CPUTemplate, HostCPU: f.HostCPU, HostCPUFeatures: w.hostCPU,
		VCPUs: effectiveVCPUs(spec), MemoryMiB: effectiveMemoryMiB(spec), DiskMiB: effectiveDiskMiB(spec),
		BootArgs: f.bootArgs("", f.inits.of(f.templateRootfs(spec)), true), HugePages: f.hugePages(effectiveMemoryMiB(spec)),
		Drive: f.rootDrive(f.layout("template")), Balloon: f.balloon(), Jailer: f.Jailer != "",
		Volumes: f.volumeSlots(),
		Live:    f.liveShape(spec),
	}
	if p := f.toolchainImage(spec); p != "" {
		var err error
		if m.ToolchainHash, err = w.sums.of(ctx, p); err != nil {
			return "", err
		}
	}
	if p := f.cpuProfile(); p != nil {
		m.CPUProfile = p.name + " " + shortHash(string(p.config))
	}
	for _, x := range []struct {
		path string
		sum  *string
	}{{f.Binary, &m.FirecrackerHash}, {f.KernelPath, &m.KernelHash}, {f.templateRootfs(spec), &m.ImageHash}} {
		var err error
		if *x.sum, err = w.sums.of(ctx, x.path); err != nil {
			return "", err
		}
	}
	b, err := json.Marshal(m)
	return string(b), err
}

// cpuDetails is a hash of what tells the CPUs of two machines apart for a guest:
// the model does not say what a hypervisor hides, or which microcode runs. It is
// "" when /proc/cpuinfo says nothing of it.
func cpuDetails(cpuinfo string) string {
	names := []string{
		"vendor_id", "cpu family", "model", "model name", "stepping", "microcode", "flags", "vmx flags", "bugs", "address sizes",
		"CPU implementer", "CPU architecture", "CPU variant", "CPU part", "CPU revision", "Features",
	}
	h, any := sha256.New(), false
	first, _, _ := strings.Cut(cpuinfo, "\n\n")
	for line := range strings.Lines(first) {
		k, v, _ := strings.Cut(line, ":")
		if k = strings.TrimSpace(k); slices.Contains(names, k) {
			any = true
			fmt.Fprintf(h, "%q %q\n", k, strings.TrimSpace(v))
		}
	}
	if !any {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fileSums remembers the hashes of files that don't change.
type fileSums struct {
	mu   sync.Mutex
	sums map[string]fileSum // by path
}

type fileSum struct{ version, sum string }

func (s *fileSums) of(ctx context.Context, path string) (string, error) {
	in, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	version := func() (string, error) {
		st, err := in.Stat()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%d %d %d", st.Size(), st.ModTime().UnixNano(), inode(st)), nil
	}
	was, err := version()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	known := s.sums[path]
	s.mu.Unlock()
	if known.version == was {
		return known.sum, nil
	}
	sum, err := snapshot.ContentHash(ctx, in)
	if err != nil {
		return "", err
	}
	if now, err := version(); err != nil || now != was {
		return "", cmp.Or(err, fmt.Errorf("%s changed while it was read", path))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sums == nil {
		s.sums = map[string]fileSum{}
	}
	s.sums[path] = fileSum{was, sum}
	return sum, nil
}

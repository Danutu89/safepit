package runtime

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Ready VMs.
//
// Restoring a template snapshot costs a create the start of a VMM, a copy of the
// memory and its turn among the loads. With Options.ReadyVMs the node does that
// ahead of time for a few VMs, and a create only has to resume one and give it an
// identity, with the same call that ends every restore (identify).
//
// A ready VM is a restored copy of the template's VM, paused as soon as its agent
// answered. It belongs to nobody: it has no environment, CA, policy or token, its
// agent is still locked, and no socket is there for its egress. It is used once:
// a create that takes one keeps it or destroys it. Its random generator is still
// that of every other copy, which is harmless while it is paused and locked;
// identify gives it 64 fresh bytes before it does anything for anybody.
//
// The VM is born with a jail, a user and a cgroup of its own, under a name of its
// own (ready-...), and keeps them for life: a cgroup v2 can't be renamed, and
// moving the VMM to another one would leave its memory charged to the first.
// So the sandbox points at the VM (vmName), and never the other way round.
//
// All of it gives way to sandboxes: VMs are made one at a time when no sandbox
// starts, through the queue of all restores; they go first when the machine runs
// out of memory; and whatever is wrong with one, the create restores the snapshot
// itself, as without them.

const (
	readyPrefix = "ready-"
	// DefaultReadyMemoryMiB is what all ready VMs together may hold.
	DefaultReadyMemoryMiB = 2048
	// readyPause without a create before the node makes one.
	readyPause = 100 * time.Millisecond
	// readyCheck is how often the node looks whether those it has may stay.
	readyCheck = 2 * time.Second
	// Templates and sizes used within this time share the ready VMs. When there
	// are none, the last one used keeps them.
	readyUnused = 10 * time.Minute
	// Ready VMs go while the machine has less memory available than this, and
	// none is made unless twice as much stays available after it.
	readySpareMemory = 1 << 30
	// readyAnswer is how long a create waits for a VM that was already answering
	// before it does without.
	readyAnswer = 5 * time.Second
	// readyRetry is the pause after one could not be made.
	readyRetry = 30 * time.Second
	// The kernel's highest: when memory runs out, these VMMs are killed first.
	readyOOMScore = "1000"
)

type fcReady struct {
	mu        sync.Mutex
	limit     int   // VMs; 0 is off
	maxMemory int64 // of all of them
	vms       map[string][]*readyVM
	cost      map[string]int64 // what the last VM of a template snapshot held
	tooLarge  map[string]bool  // logged
	retry     time.Time
	closed    bool
	served    int64
	missed    int64

	changed chan struct{}
	stop    context.CancelFunc
	loop    sync.WaitGroup

	// Replaced in tests.
	pause, check time.Duration
	room         func() (Room, error)
	memory       func(*fcInst) int64
}

// readyVM is one that waits. Whoever takes it off the list has it alone.
type readyVM struct {
	id     string
	in     *fcInst
	memory int64
	oom    string // its OOM score as a sandbox; empty when it was not changed
}

// readyWant is how many VMs of one template snapshot the node wants to have.
type readyWant struct {
	key  string
	spec Spec // its shape
	n    int
	// asked is how many creates there were, used when the last one was.
	asked int
	used  time.Time
}

// ReadySize is how many VMs of one template and size are ready.
type ReadySize struct {
	Template  string `json:"template"`
	VCPUs     int    `json:"vcpus"`
	MemoryMiB int    `json:"memory_mib"`
	DiskMiB   int    `json:"disk_mib"`
	VMs       int    `json:"vms"`
	// MemoryBytes is what they hold together.
	MemoryBytes int64 `json:"memory_bytes"`
}

// ReadyStats says what ready VMs cost and what they are good for.
type ReadyStats struct {
	Limit          int         `json:"limit"`
	VMs            int         `json:"vms"`
	MemoryBytes    int64       `json:"memory_bytes"`
	MaxMemoryBytes int64       `json:"max_memory_bytes"`
	Served         int64       `json:"served"` // creates that got one
	Missed         int64       `json:"missed"` // creates that restored the snapshot instead
	Sizes          []ReadySize `json:"sizes"`
}

// shape is what a template snapshot depends on, and nothing about whose the
// sandbox is.
func (s Spec) shape() Spec {
	return Spec{Template: s.Template, VCPUs: s.VCPUs, MemoryMiB: s.MemoryMiB, DiskMiB: s.DiskMiB}
}

// vmName is the name that the jail and the cgroup of a sandbox's VM have: that of
// the ready VM it was made from, or its own id.
func (f *Firecracker) vmName(id string) string {
	if name, ok := f.names.Load(id); ok {
		return name.(string)
	}
	return id
}

// openReady starts making ready VMs, at most n that hold memMiB together.
func (f *Firecracker) openReady(n, memMiB int) {
	p := &f.ready
	p.pause, p.check = cmp.Or(p.pause, readyPause), cmp.Or(p.check, readyCheck)
	if p.room == nil {
		p.room = func() (Room, error) { return roomIn(f.DataDir) }
	}
	if p.memory == nil {
		p.memory = vmmMemory
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.limit, p.maxMemory = n, int64(cmp.Or(memMiB, DefaultReadyMemoryMiB))<<20
	p.vms, p.cost, p.tooLarge = map[string][]*readyVM{}, map[string]int64{}, map[string]bool{}
	p.changed, p.stop = make(chan struct{}, 1), cancel
	p.mu.Unlock()
	p.loop.Add(2)
	go func() {
		defer p.loop.Done()
		f.fillReady(ctx)
	}()
	// Apart, since a VM or its disk can take a while to make.
	go func() {
		defer p.loop.Done()
		for tick := time.NewTicker(p.check); ; {
			select {
			case <-ctx.Done():
				tick.Stop()
				return
			case <-tick.C:
				f.trimReady(f.planReady())
			}
		}
	}()
}

// closeReady ends the making of VMs, and no create gets one any more. Those there
// are go with the sandboxes, in Close.
func (f *Firecracker) closeReady() { f.endReady() }

// endReady is closeReady that returns the VMs there are.
func (f *Firecracker) endReady() (left map[string][]*readyVM) {
	p := &f.ready
	p.mu.Lock()
	left = p.vms
	p.closed, p.vms = true, nil
	if p.stop != nil {
		p.stop()
	}
	p.mu.Unlock()
	p.loop.Wait()
	return left
}

// ReadyVMs reports on the ready VMs; false when the node keeps none.
func (f *Firecracker) ReadyVMs() (ReadyStats, bool) {
	p := &f.ready
	p.mu.Lock()
	defer p.mu.Unlock()
	st := ReadyStats{Limit: p.limit, MaxMemoryBytes: p.maxMemory, Served: p.served, Missed: p.missed, Sizes: []ReadySize{}}
	for _, vms := range p.vms {
		if len(vms) == 0 {
			continue
		}
		s := vms[0].in.spec
		size := ReadySize{Template: templateName(s), VCPUs: effectiveVCPUs(s),
			MemoryMiB: effectiveMemoryMiB(s), DiskMiB: effectiveDiskMiB(s), VMs: len(vms)}
		for _, vm := range vms {
			size.MemoryBytes += vm.memory
		}
		st.Sizes = append(st.Sizes, size)
		st.VMs += size.VMs
		st.MemoryBytes += size.MemoryBytes
	}
	slices.SortFunc(st.Sizes, func(a, b ReadySize) int {
		return cmp.Or(cmp.Compare(a.Template, b.Template), a.MemoryMiB-b.MemoryMiB, a.VCPUs-b.VCPUs, a.DiskMiB-b.DiskMiB)
	})
	return st, p.limit > 0
}

// held is the memory of all of them. Caller holds p.mu.
func (p *fcReady) held() (sum int64) {
	for _, vms := range p.vms {
		for _, vm := range vms {
			sum += vm.memory
		}
	}
	return sum
}

// heldMemory is what ready VMs give back when a sandbox needs it.
func (p *fcReady) heldMemory() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held()
}

func (p *fcReady) wake() {
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

// ---- Making them ----

// fillReady makes VMs until ctx ends.
func (f *Firecracker) fillReady(ctx context.Context) {
	p := &f.ready
	for ctx.Err() == nil {
		wait := p.check
		if want, ok := f.nextReady(f.planReady()); ok {
			if quiet := f.untilQuiet(); quiet > 0 {
				wait = min(wait, quiet)
			} else {
				if err := f.makeReady(ctx, want); err != nil && ctx.Err() == nil {
					level := slog.LevelWarn
					if errors.Is(err, errNoRoom) { // there may be, later
						level = slog.LevelDebug
					}
					slog.Log(ctx, level, "no VM made ready for the next sandboxes", "template", templateName(want.spec),
						"memory_mib", effectiveMemoryMiB(want.spec), "err", err)
					p.mu.Lock()
					p.retry = time.Now().Add(readyRetry)
					p.mu.Unlock()
				}
				continue
			}
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-p.changed:
		case <-t.C:
		}
		t.Stop()
	}
}

// untilQuiet is how long to wait before a VM may be made: while no sandbox
// starts, and a moment after the last create, since others often follow it.
func (f *Firecracker) untilQuiet() time.Duration {
	w := &f.warm
	w.mu.Lock()
	building := w.building
	w.mu.Unlock()
	if building || f.launching.Load() > 0 {
		return f.ready.pause
	}
	return f.ready.pause - time.Since(time.Unix(0, w.lastSeen.Load()))
}

// planReady shares the ready VMs among the template snapshots used recently: the
// same number for each, and the remainder to those asked for most. When there are
// more of them than VMs, those asked for most get one.
func (f *Firecracker) planReady() []readyWant {
	w := &f.warm
	var plan []readyWant
	w.mu.Lock()
	for key, t := range w.templates {
		if t.ready && t.shape != nil {
			plan = append(plan, readyWant{key: key, spec: *t.shape, asked: t.asked, used: t.used})
		}
	}
	w.mu.Unlock()
	// A snapshot stays for a while after its template changed or was deleted.
	plan = slices.DeleteFunc(plan, func(a readyWant) bool {
		key, err := f.warmKey(a.spec)
		return err != nil || key != a.key
	})
	if len(plan) == 0 {
		return nil
	}
	last := slices.MaxFunc(plan, func(a, b readyWant) int { return cmp.Or(a.used.Compare(b.used), strings.Compare(a.key, b.key)) })
	plan = slices.DeleteFunc(plan, func(a readyWant) bool { return a.key != last.key && time.Since(a.used) > readyUnused })
	slices.SortFunc(plan, func(a, b readyWant) int { return cmp.Or(b.asked-a.asked, strings.Compare(a.key, b.key)) })
	limit := f.ready.limit
	plan = plan[:min(len(plan), limit)]
	for i := range plan {
		plan[i].n = limit / len(plan)
		if i < limit%len(plan) {
			plan[i].n++
		}
	}
	return plan
}

// trimReady drops the VMs that ended, those that the plan has no place for, and as
// many as the machine needs to have memory for its sandboxes.
func (f *Firecracker) trimReady(plan []readyWant) {
	p := &f.ready
	want := map[string]int{}
	for _, a := range plan {
		want[a.key] = a.n
	}
	var drop []*readyVM
	p.mu.Lock()
	for key, vms := range p.vms {
		var keep []*readyVM
		for _, vm := range vms {
			ended := vm.ended()
			if ended { // the next one may end too
				p.retry = time.Now().Add(readyRetry)
			}
			if ended || len(keep) >= want[key] {
				drop = append(drop, vm)
			} else {
				keep = append(keep, vm)
			}
		}
		if len(keep) == 0 {
			delete(p.vms, key)
		} else {
			p.vms[key] = keep
		}
	}
	p.mu.Unlock()
	for _, vm := range drop {
		f.dropReady(vm)
	}
	for f.memoryLow() {
		vm := p.largest()
		if vm == nil {
			return
		}
		slog.Info("a ready VM is dropped: the machine is short of memory", "memory_mib", vm.memory>>20)
		f.dropReady(vm)
	}
}

func (f *Firecracker) memoryLow() bool {
	room, err := f.ready.room()
	return err == nil && room.MemoryBytes >= 0 && room.MemoryBytes < readySpareMemory
}

// largest takes the VM off the list that gives back the most memory.
func (p *fcReady) largest() *readyVM {
	p.mu.Lock()
	defer p.mu.Unlock()
	from, most := "", int64(-1)
	for key, vms := range p.vms {
		if len(vms) > 0 && vms[len(vms)-1].memory > most {
			from, most = key, vms[len(vms)-1].memory
		}
	}
	return p.pop(from)
}

// pop takes one VM off the list, or returns nil. Caller holds p.mu.
func (p *fcReady) pop(key string) *readyVM {
	vms := p.vms[key]
	if len(vms) == 0 {
		return nil
	}
	vm := vms[len(vms)-1]
	p.vms[key] = vms[:len(vms)-1]
	return vm
}

func (vm *readyVM) ended() bool {
	p, ok := vm.in.proc.(watchedVMM)
	return ok && closed(p.exited())
}

// dropReady ends a VM that is off the list. One that can't be removed stays known
// to the runtime, whose Close tries again.
func (f *Firecracker) dropReady(vm *readyVM) {
	if err := f.Destroy(context.Background(), vm.id); err != nil && !errors.Is(err, ErrNotFound) {
		slog.Error("a ready VM is still there", "vm", vm.id, "err", err)
	}
}

// nextReady picks what to make: the one of the plan that has the fewest, among
// those there is room for.
func (f *Firecracker) nextReady(plan []readyWant) (readyWant, bool) {
	p := &f.ready
	room, err := p.room()
	if err != nil || room.DiskBytes < warmSpareDisk {
		return readyWant{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || time.Now().Before(p.retry) {
		return readyWant{}, false
	}
	best, fewest, held := -1, 0, p.held()
	for i, a := range plan {
		cost, known := p.cost[a.key]
		if !known {
			cost = warmMemory(a.spec) + fcCgroupMemExtra<<20
		}
		if cost > p.maxMemory && !p.tooLarge[a.key] {
			p.tooLarge[a.key] = true
			slog.Warn("no ready VMs of this size: one takes more memory than all of them may (--ready-vms-memory)",
				"template", templateName(a.spec), "memory_mib", effectiveMemoryMiB(a.spec), "takes_mib", cost>>20, "limit_mib", p.maxMemory>>20)
		}
		have := len(p.vms[a.key])
		switch {
		case have >= a.n || held+cost > p.maxMemory:
		case room.MemoryBytes >= 0 && room.MemoryBytes < cost+2*readySpareMemory:
		case best < 0 || have < fewest:
			best, fewest = i, have
		}
	}
	if best < 0 {
		return readyWant{}, false
	}
	return plan[best], true
}

// makeReady restores one VM and puts it on the list.
func (f *Firecracker) makeReady(ctx context.Context, want readyWant) error {
	w := &f.warm
	w.mu.Lock()
	t := w.templates[want.key]
	if t == nil || !t.ready {
		w.mu.Unlock()
		return nil // gone since the plan
	}
	t.users++
	// Where disks are copied, not at the full speed of the machine's disk.
	needsDisk, held := w.stopDisks != nil && len(t.disks) == 0, 0
	for _, o := range w.templates {
		held += len(o.disks)
	}
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		t.users--
		w.mu.Unlock()
		// It took a ready disk, if there are any: another one can be made.
		select {
		case w.created <- struct{}{}:
		default:
		}
	}()

	if needsDisk && !f.addDiskOf(ctx, want.key, t, held) {
		return fmt.Errorf("%w for a copy of the disk", errNoRoom)
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	spec := want.spec
	spec.ID = readyPrefix + hex.EncodeToString(suffix[:])
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(f.BootTimeout, DefaultBootTimeout))
	defer cancel()
	if _, err := f.restoreTemplate(ctx, spec, filepath.Join(f.warmDir(), want.key), func(context.Context) error { return nil }); err != nil {
		return err
	}
	in, err := f.get(spec.ID)
	if err != nil {
		return err
	}
	vm := &readyVM{id: spec.ID, in: in}
	if err := f.setPaused(ctx, vm.id, true); err != nil {
		f.dropReady(vm)
		return err
	}
	vm.memory = f.ready.memory(in)
	vm.oom = raiseOOMScore(in)

	p := &f.ready
	p.mu.Lock()
	p.cost[want.key] = vm.memory
	fits := !p.closed && p.held()+vm.memory <= p.maxMemory
	if fits {
		p.vms[want.key] = append(p.vms[want.key], vm)
	}
	p.mu.Unlock()
	if !fits {
		f.dropReady(vm) // it holds more than was expected: the next plan knows
	}
	return nil
}

// vmmMemory is what the VMM of in takes of the machine's memory.
func vmmMemory(in *fcInst) int64 {
	if p, ok := in.proc.(*execProcess); ok {
		if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", p.pid())); err == nil {
			_, rest, _ := strings.Cut(string(b), "\nPss:")
			var kib int64
			if n, _ := fmt.Sscanf(rest, "%d kB", &kib); n == 1 {
				return kib << 10
			}
		}
	}
	return warmMemory(in.spec)
}

// raiseOOMScore makes the kernel choose this VMM before any sandbox when the
// machine is out of memory. It returns what setOOMScore needs to undo that.
func raiseOOMScore(in *fcInst) (old string) {
	p, ok := in.proc.(*execProcess)
	if !ok {
		return ""
	}
	b, err := os.ReadFile(oomScoreFile(p.pid()))
	if err != nil || os.WriteFile(oomScoreFile(p.pid()), []byte(readyOOMScore), 0) != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func setOOMScore(in *fcInst, score string) error {
	p, ok := in.proc.(*execProcess)
	if !ok || score == "" {
		return nil
	}
	return os.WriteFile(oomScoreFile(p.pid()), []byte(score), 0)
}

func oomScoreFile(pid int) string { return fmt.Sprintf("/proc/%d/oom_score_adj", pid) }

// ---- Using them ----

// createReady makes a sandbox of a ready VM of the template snapshot key. It
// returns nil when there is none, or none that works: the caller then restores the
// snapshot, and finds everything as it was.
func (f *Firecracker) createReady(ctx context.Context, spec Spec, key string) *Instance {
	p := &f.ready
	p.mu.Lock()
	on := p.limit > 0 && !p.closed
	p.mu.Unlock()
	if !on || f.reserve(spec.ID) != nil {
		return nil // the usual way says what is wrong with the id
	}
	defer p.wake()
	var vm *readyVM
	for {
		p.mu.Lock()
		if vm = p.pop(key); vm == nil {
			p.missed++
		}
		p.mu.Unlock()
		if vm == nil || !vm.ended() {
			break
		}
		f.dropReady(vm)
	}
	var err error
	if vm != nil {
		if err = f.giveReady(ctx, spec, vm); err == nil {
			p.mu.Lock()
			p.served++
			p.mu.Unlock()
			return &Instance{ID: spec.ID, Runtime: f.Name(), StartedAt: vm.in.started, GuestTold: true}
		}
		// It may know the sandbox's environment by now.
		f.names.Delete(spec.ID)
		f.dropReady(vm)
		p.mu.Lock()
		p.missed++
		p.mu.Unlock()
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "a ready VM did not work: the sandbox is restored from the template snapshot", "sandbox", spec.ID, "err", err)
		}
	}
	f.mu.Lock()
	delete(f.slots, spec.ID)
	f.mu.Unlock()
	return nil
}

// giveReady turns a ready VM into the sandbox spec, whose id is reserved.
func (f *Firecracker) giveReady(ctx context.Context, spec Spec, vm *readyVM) error {
	ctx, cancel := context.WithTimeout(ctx, readyAnswer)
	defer cancel()
	// The node already listens for the sandbox's egress, in the directory that a
	// VM of its own would have. The same socket gets a second name in the jail of
	// this one; the first stays until all went well, for the usual way.
	own, l := f.layoutOf(spec.ID), vm.in.layout
	const sock = "v.sock_10001"
	if err := os.Link(own.hostPath(sock), l.hostPath(sock)); err == nil {
		if err := f.giveToVMM(l, vm.id, sock); err != nil {
			return fmt.Errorf("egress socket: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("egress socket: %w", err)
	}
	if err := setOOMScore(vm.in, vm.oom); err != nil {
		return err
	}
	if err := f.setPaused(ctx, vm.id, false); err != nil {
		return err
	}
	f.names.Store(spec.ID, vm.id)
	if err := f.identify(ctx, spec); err != nil {
		return err
	}
	f.mu.Lock()
	in := vm.in
	in.id, in.spec, in.started = spec.ID, spec, time.Now()
	delete(f.insts, vm.id)
	f.insts[spec.ID] = in
	f.slots[spec.ID] = f.slots[vm.id]
	delete(f.slots, vm.id)
	f.mu.Unlock()
	noteSandbox(l, spec.ID)
	if err := os.RemoveAll(own.sandboxDir); err != nil {
		slog.WarnContext(ctx, "an empty sandbox directory is still there", "dir", own.sandboxDir, "err", err)
	}
	slog.InfoContext(ctx, "sandbox made from a ready VM", "sandbox", spec.ID, "vm", vm.id)
	return nil
}

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// A sandbox gets more disk while it runs, and where its VM can do it also another
// number of vCPUs and memory (resize_live.go). Everything else and a smaller disk
// need a start from the disk: they wait in Spec.Next for a restart or a rebuild.
// Waking from a pause or from hibernation is none, since it goes on with the memory
// of before.
//
// A restart goes like a rebuild: the new VM starts beside the old one, on a copy
// of its disk, and takes its place only once it answers. Until then a failure
// costs a restart of the sandbox's programs, and no file.

const errNoResize = publicError("only the firecracker runtime can change the size of a sandbox: create a new one in the size you need")

// sizeError is a size that this node can't give.
type sizeError struct{ why string }

func (e *sizeError) Error() string { return e.why }

// sizes is what view tells of an entry's spec, which only the holder of e.op may
// read.
type sizes struct {
	now    proto.Size
	next   *proto.Size
	revert *proto.SizeRevert
}

// setSpec changes e's spec. Caller holds e.op, or has e for itself.
func (e *entry) setSpec(s runtime.Spec) {
	if now := e.spec.Size(); e.sizes.Load() != nil && now != s.Size() {
		e.meter.upTo(e) // in the size that it had
	}
	revert := s.Revert
	if is := e.sizes.Load(); revert != nil && is != nil && is.revert != nil && is.revert.At.Equal(revert.At) {
		revert = is.revert // with what it waits for
	}
	e.spec = s
	e.sizes.Store(&sizes{now: s.Size(), next: s.Next, revert: revert})
}

// measureDisk puts the disk that e really has in its spec. Caller holds e.op.
func (n *Node) measureDisk(e *entry) {
	rt, ok := n.cfg.Runtime.(runtime.Resizer)
	if !ok {
		return
	}
	if has, err := rt.DiskMiB(e.vm()); err == nil && has > e.spec.Size().DiskMiB {
		s := e.spec
		s.DiskMiB = has
		e.setSpec(s)
	}
}

// nextSize is the size e gets when it starts from its disk.
func nextSize(e *entry) proto.Size { return startSize(e.spec) }

// saveSpec is setSpec that also changes what the next process reads. Caller
// holds e.op.
func (n *Node) saveSpec(e *entry, s runtime.Spec) error {
	if e.recorded {
		if err := n.record(e, e.policy, s); err != nil {
			return fmt.Errorf("node: hibernation record: %w", err)
		}
	}
	if e.kept {
		if err := n.saveRunning(e, e.policy, s); err != nil {
			return err
		}
	}
	e.setSpec(s)
	return nil
}

func (n *Node) handleResize(w http.ResponseWriter, r *http.Request) {
	var req proto.ResizeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s, err := n.Resize(r.Context(), r.PathValue("id"), req)
	n.reply(w, r, s, err)
}

// Resize changes the size of a sandbox. With req.Restart it returns once the
// restart has begun, which goes on as a rebuild does: see Rebuild.
func (n *Node) Resize(ctx context.Context, id string, req proto.ResizeRequest) (*proto.NodeSandbox, error) {
	rt, ok := n.cfg.Runtime.(runtime.Resizer)
	if !ok {
		return nil, errNoResize
	}
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	locked := true
	defer func() {
		if locked {
			e.op.Unlock()
		}
	}()
	if st := e.state.get(); st == proto.StateError { // see stuck
		return nil, publicError("sandbox is " + st)
	}
	if !e.suspendedAt.IsZero() {
		return nil, errSuspended
	}
	if s := req.RevertAfterSec; s != 0 && (s < proto.MinRevertAfterSec || s > proto.MaxRevertAfterSec || req.Restart) {
		return nil, &sizeError{fmt.Sprintf("revert_after_sec must be from %d to %d, and without restart", proto.MinRevertAfterSec, proto.MaxRevertAfterSec)}
	}
	if req.DiskMiB != 0 || req.Restart || req.RevertAfterSec != 0 {
		if err := n.ensureRunning(ctx, e); err != nil {
			return nil, err
		}
	}
	n.measureDisk(e)
	now := e.spec.Size()
	next, start, back, err := aim(e.spec, req, time.Now())
	if err != nil {
		return nil, err
	}
	if err := n.checkSize(now, next); err != nil {
		return nil, err
	}
	if req.Restart || req.RevertAfterSec != 0 { // and again, but then nobody hears why not
		done, err := n.roomToGrow(e, next)
		if err != nil {
			return nil, err
		}
		done()
	}
	if req.DiskMiB != 0 && next.DiskMiB < now.DiskMiB { // and again once it starts from it
		used, err := n.usedDisk(ctx, e)
		if err == nil {
			err = fits(used, next.DiskMiB)
		}
		if err != nil {
			return nil, err
		}
	}
	// What needs no restart. With one that has to be, there is no use in it.
	was, restart, held := now, req.Restart, func() {}
	defer func() { held() }()
	// One that is larger for a while and is to start again does that in its own size.
	if !restart || next.DiskMiB >= now.DiskMiB && back == nil {
		now, held = n.resizeLive(ctx, e, next)
	}
	if req.RevertAfterSec != 0 && (now.VCPUs != next.VCPUs || now.MemoryMiB != next.MemoryMiB) {
		n.undoLive(ctx, e, was, now)
		return nil, errNeedsRestart
	}
	if now != was && now.VCPUs == next.VCPUs && now.MemoryMiB == next.MemoryMiB {
		restart = false // it was asked for the size
	}
	if next.DiskMiB > now.DiskMiB && !restart {
		grown, err := n.growDisk(ctx, rt, e, next.DiskMiB)
		if err != nil {
			if now != was { // that is done, and the disk is not asked for any more
				start.DiskMiB = nextSize(e).DiskMiB
				err = errors.Join(err, n.saveLive(ctx, e, was, now, start, back))
				n.tellSize(ctx, e, was, proto.ResizedRequest)
			}
			return nil, err
		}
		if grown {
			now.DiskMiB = next.DiskMiB
		}
		restart = req.Restart && !grown
	}
	if err := n.saveLive(ctx, e, was, now, start, back); err != nil {
		return nil, err
	}
	n.tellSize(ctx, e, was, proto.ResizedRequest)
	held() // a restart holds a place of its own
	held = func() {}
	if !req.Restart {
		return n.view(e), nil
	}
	if !restart {
		// Who asked for a restart waits for its end.
		locked = false
		return n.startRebuild(e, proto.RebuildResize, func(context.Context, *rebuild) error { return nil }), nil
	}
	locked = false // startRebuild unlocks it
	return n.startRebuild(e, proto.RebuildResize, func(ctx context.Context, r *rebuild) error {
		return n.restart(ctx, rt, e, r)
	}), nil
}

// checkSize refuses what this machine doesn't have, for what gets bigger: like a
// create, a resize reserves nothing, but it can't promise more than there is.
func (n *Node) checkSize(now, next proto.Size) error {
	switch {
	case next.VCPUs < 1 || next.VCPUs > proto.MaxVCPUs:
		return &sizeError{fmt.Sprintf("vcpus must be from 1 to %d", proto.MaxVCPUs)}
	case next.MemoryMiB < proto.MinMemoryMiB && next.MemoryMiB != now.MemoryMiB || next.MemoryMiB > proto.MaxMemoryMiB:
		return &sizeError{fmt.Sprintf("memory_mib must be from %d to %d", proto.MinMemoryMiB, proto.MaxMemoryMiB)}
	case next.DiskMiB < proto.MinDiskMiB && next.DiskMiB != now.DiskMiB || next.DiskMiB > proto.MaxDiskMiB:
		return &sizeError{fmt.Sprintf("disk_mib must be from %d to %d", proto.MinDiskMiB, proto.MaxDiskMiB)}
	}
	if cpus := goruntime.NumCPU(); next.VCPUs > now.VCPUs && next.VCPUs > cpus {
		return &sizeError{fmt.Sprintf("the server of this sandbox has %d CPUs: it can't give it %d", cpus, next.VCPUs)}
	}
	res := n.resources()
	if res == nil {
		return nil
	}
	if all := res.MemoryMiB; all > 0 && next.MemoryMiB > now.MemoryMiB && int64(next.MemoryMiB) > all {
		return &sizeError{fmt.Sprintf("the server of this sandbox has %d MiB of memory: it can't give it %d", all, next.MemoryMiB)}
	}
	all := res.ForSandboxes()
	if all.MemoryMiB != proto.NotCounted && next.MemoryMiB > now.MemoryMiB && int64(next.MemoryMiB) > all.MemoryMiB {
		return &sizeError{fmt.Sprintf("the server of this sandbox gives its sandboxes %d MiB of memory in all: it can't give this one %d", all.MemoryMiB, next.MemoryMiB)}
	}
	if all.VCPUs != proto.NotCounted && next.VCPUs > now.VCPUs && int64(next.VCPUs) > all.VCPUs {
		return &sizeError{fmt.Sprintf("the server of this sandbox gives its sandboxes %d vCPUs in all: it can't give this one %d", all.VCPUs, next.VCPUs)}
	}
	if all := res.DiskMiB; all > 0 && next.DiskMiB > now.DiskMiB && int64(next.DiskMiB) > all {
		return &sizeError{fmt.Sprintf("the disk of the server of this sandbox has %d MiB: it can't give it %d", all, next.DiskMiB)}
	}
	return nil
}

// growTimeout is for the guest: its kernel writes the tables of the new part.
const growTimeout = 2 * time.Minute

// growDisk gives a sandbox more disk while it runs. It reports false for an
// agent that is too old to use it before the next start. Caller holds e.op.
func (n *Node) growDisk(ctx context.Context, rt runtime.Resizer, e *entry, diskMiB int) (bool, error) {
	// Not left half way: a second try would do, but nobody may ask for one.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), growTimeout)
	defer cancel()
	if err := rt.GrowDisk(ctx, e.vm(), diskMiB); err != nil {
		return false, err
	}
	err := e.guestCli.Grow(ctx, proto.GrowRequest{DiskBytes: int64(diskMiB) << 20})
	var se *guest.StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("node: grow the filesystem: %w", err)
	}
	e.touch()
	n.log.InfoContext(ctx, "disk grown", "sandbox", e.id, "disk_mib", diskMiB)
	return true, nil
}

// restart starts e again from its disk, in the size that waits for it. Caller
// holds e.op.
func (n *Node) restart(ctx context.Context, rt runtime.Resizer, e *entry, r *rebuild) error {
	r.step("waking the sandbox")
	if err := n.ensureRunning(ctx, e); err != nil {
		return err
	}
	used, err := n.usedDisk(ctx, e)
	if err != nil {
		return err
	}
	if to := nextSize(e).DiskMiB; to < e.spec.Size().DiskMiB {
		if err := fits(used, to); err != nil {
			n.keepDisk(e)
			return err
		}
	}
	if err := n.roomForAnother("a resize", e, used); err != nil {
		return err
	}
	grown, err := n.roomToGrow(e, nextSize(e))
	if err != nil {
		return err
	}
	defer grown()
	// As in rebuild: no other process may adopt a VM in the middle of this.
	if err := n.unkeep(e); err != nil {
		return err
	}
	defer n.keep(e)
	back := func() { // to the old one
		ctx, cancel := detach(context.Background())
		defer cancel()
		if err := n.ensureRunning(ctx, e); err != nil {
			n.log.ErrorContext(ctx, "a sandbox does not run again after a failed restart", "sandbox", e.id, "err", err)
			return
		}
		n.startServices(e)
	}
	r.step("stopping the programs")
	if err := n.stopPrograms(ctx, e); err != nil {
		back()
		return err
	}
	if err := n.settle(ctx, e); err != nil {
		back()
		return err
	}
	r.step("starting on the same disk")
	next, err := n.stage(ctx, e, func(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
		return rt.StartFrom(ctx, e.vm(), spec)
	})
	if err != nil {
		var se *runtime.ShrinkError
		if errors.As(err, &se) {
			n.keepDisk(e)
		}
		back()
		return err
	}
	r.step("starting the services")
	if err := n.introduceWith(ctx, e, next); err != nil {
		n.discard(next)
		back()
		return err
	}
	n.replaceBy(e, next)
	e.state.set(proto.StateRunning)
	return nil
}

// settle leaves e paused, with all that its guest wrote on its disk.
func (n *Node) settle(ctx context.Context, e *entry) error {
	res, err := e.guestCli.Exec(ctx, proto.ExecRequest{Cmd: []string{"sync"}, Cwd: "/"})
	if err != nil {
		return fmt.Errorf("write the files to the disk: %w", err)
	}
	if res.ExitCode != 0 {
		return publicError("the files could not be written to the disk: " + brief(res.Stderr+res.Error))
	}
	if err := n.pullAuth(ctx, e, false); err != nil {
		return err
	}
	e.guestRT.CloseIdleConnections()
	if err := n.cfg.Runtime.Pause(ctx, e.vm()); err != nil {
		return err
	}
	e.state.set(proto.StatePaused)
	e.pausedAt = time.Now()
	return nil
}

// usedDisk is what the files of e take on its disk, in bytes.
func (n *Node) usedDisk(ctx context.Context, e *entry) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	res, err := e.guestCli.Exec(ctx, proto.ExecRequest{Cmd: []string{"df", "-kP", "/"}, Cwd: "/"})
	if err != nil {
		return 0, fmt.Errorf("measure the disk: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if f := strings.Fields(lines[len(lines)-1]); res.ExitCode == 0 && len(lines) > 1 && len(f) > 2 {
		if kb, err := strconv.ParseInt(f[2], 10, 64); err == nil && kb >= 0 && kb < 1<<40 {
			return kb << 10, nil
		}
	}
	return 0, publicError("the disk could not be measured: " + brief(res.Stderr+res.Error))
}

// keepDisk forgets a smaller disk that can't be had, so that it is not tried
// again by whoever restarts or rebuilds the sandbox next. Caller holds e.op.
func (n *Node) keepDisk(e *entry) {
	next, now := nextSize(e), e.spec.Size()
	next.DiskMiB = now.DiskMiB
	if err := n.saveSpec(e, waitsFor(e.spec, next)); err != nil {
		n.log.Error("save the size of a sandbox", "sandbox", e.id, "err", err)
	}
}

// fits refuses a disk of diskMiB for files of used bytes.
func fits(used int64, diskMiB int) error {
	if least := leastDisk(used); diskMiB < least {
		return publicError(fmt.Sprintf("its files take %d MiB: the disk can't have less than %d MiB, and %d were asked for", used>>20, least, diskMiB))
	}
	return nil
}

// leastDisk is the smallest disk, in MiB, for files of this many bytes: a tenth
// more and 256 MiB, for the tables of the filesystem and for the sandbox to go
// on working.
func leastDisk(used int64) int {
	return int((used+used/10)>>20) + 256
}

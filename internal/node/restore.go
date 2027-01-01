package node

import (
	"cmp"
	"context"
	"fmt"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// RestoreInPlace gives a sandbox the files of a named snapshot, and its memory
// if it has any. The sandbox keeps its id, environment, egress policy and
// limits. As for a rebuild, the new system starts beside the old one and only
// then takes its place: until that moment a failure costs nothing.
func (n *Node) RestoreInPlace(ctx context.Context, id, snap string) (*proto.NodeSandbox, error) {
	return n.RestoreInPlaceAs(ctx, id, proto.NodeInPlaceRequest{SnapshotID: snap})
}

// RestoreInPlaceAs is RestoreInPlace for a snapshot that may be sealed.
func (n *Node) RestoreInPlaceAs(ctx context.Context, id string, req proto.NodeInPlaceRequest) (*proto.NodeSandbox, error) {
	snap := req.SnapshotID
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	st := e.state.get()
	if st == proto.StateError { // see stuck
		return nil, publicError("sandbox is " + st)
	}
	if !e.suspendedAt.IsZero() {
		return nil, errSuspended
	}
	if err := e.mayStart(); err != nil {
		return nil, err
	}
	if len(e.auth) > 0 {
		return nil, errSaveWithAuth
	}
	if err := n.refuseWhileRun(ctx, e); err != nil {
		return nil, err
	}
	store, m, err := n.named(ctx, snap, req.Key)
	if err != nil {
		return nil, err
	}
	if err := restoreFits(e.spec, m); err != nil {
		return nil, err
	}
	if err := n.roomForAnother("a restore", e, 0); err != nil {
		return nil, err
	}
	if st == proto.StateHibernated {
		done, err := n.roomToWake(e)
		if err != nil {
			return nil, err
		}
		defer done()
	}
	// As for a rebuild: a node that stops in the middle leaves no VM that the
	// next one adopts.
	if st != proto.StateHibernated {
		if err := n.unkeep(e); err != nil {
			return nil, err
		}
	}
	next, err := n.stageFrom(ctx, e, store, m)
	if err == nil {
		// The record of its hibernation names what it no longer is.
		if _, err = n.aboutToRun(ctx, e, false); err != nil {
			n.discard(next)
		}
	}
	if err != nil {
		if st != proto.StateHibernated && e.state.get() != proto.StateDestroyed {
			n.keep(e)
		}
		return nil, err
	}
	e.spec.Template, e.spec.NoTemplate = next.spec.Template, next.spec.NoTemplate
	n.replaceBy(e, next)
	hibernated := e.manifest != nil
	e.manifest, e.leftover = nil, false
	e.setPausedBy("")
	e.state.set(proto.StateRunning)
	e.touch()
	n.keep(e)
	if hibernated {
		n.cleanupSnapshotPrefix(hibernatePrefix(e.id))
	}
	n.log.InfoContext(ctx, "restored in place", "sandbox", e.id, "snapshot", snap)
	return n.view(e), nil
}

// restoreFits refuses a snapshot that a sandbox of this size can't become.
func restoreFits(spec runtime.Spec, m *snapshot.Manifest) error {
	type size struct{ vcpus, memory, disk int }
	of := func(vcpus, memory, disk int) size {
		return size{cmp.Or(vcpus, proto.DefaultVCPUs), cmp.Or(memory, proto.DefaultMemoryMiB), cmp.Or(disk, proto.DefaultDiskMiB)}
	}
	has := of(spec.VCPUs, spec.MemoryMiB, spec.DiskMiB)
	if m.RootOnly {
		if m.DiskMiB > has.disk {
			return conflictError(fmt.Sprintf("the snapshot needs a disk of %d MiB and the sandbox has %d MiB: create a new sandbox from it", m.DiskMiB, has.disk))
		}
		return nil
	}
	// A manifest leaves out what its sandbox left out.
	if want := of(m.VCPUs, m.MemoryMiB, m.DiskMiB); m.Runtime != "local" && want != has {
		return conflictError(fmt.Sprintf("the snapshot has the memory of a sandbox with %d vCPUs, %d MiB and a disk of %d MiB, and this one has %d, %d MiB and %d MiB: create a new sandbox from it",
			want.vcpus, want.memory, want.disk, has.vcpus, has.memory, has.disk))
	}
	return nil
}

// stageFrom is stage with a snapshot in the place of the template. The new
// system already has all that is e's.
func (n *Node) stageFrom(ctx context.Context, e *entry, store snapshot.SnapshotStore, m *snapshot.Manifest) (*entry, error) {
	next := n.newEntry(otherVM(e.id, e.vm()), e.policy)
	next.proxy = e.proxy // its CA, credentials and counters go on
	next.meter = nil     // e counts them
	if err := n.startProxy(next); err != nil {
		return nil, err
	}
	spec := e.spec
	if m.RootOnly { // it starts from its disk
		spec = spec.Resized(ownSize(spec))
	}
	spec.ID, spec.Name = next.id, e.id
	spec.Env, spec.HoldStart = nil, true
	spec.EgressAddr = next.egressAddr
	spec.Template, spec.NoTemplate = m.Template, m.NoTemplate
	next.spec = spec
	_, err := n.cfg.Runtime.Restore(ctx, spec, store, m)
	if err == nil {
		err = n.introduce(ctx, e, next)
	}
	if err == nil && !m.RootOnly {
		err = n.syncGuest(ctx, next)
	}
	if err != nil {
		n.discard(next)
		return nil, err
	}
	return next, nil
}

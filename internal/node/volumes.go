package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// Volumes. The gateway has their names and owners, and gives each to one sandbox
// at a time. This node has the disks (runtime.VolumeKeeper), and refuses by itself
// one that a VM still has, whatever the gateway thinks.
//
// The guest mounts a volume when the node says so: before its services start, and
// in the new system of a rebuild or a restart only once the old one gave it up.

// codedError is a conflictError with a code for programs.
type codedError struct{ code, msg string }

func (e *codedError) Error() string { return e.msg }

var (
	errVolumeInUse = &codedError{proto.CodeVolumeInUse, "the volume is in use: a sandbox has it, or is still being deleted"}
	errNoVolumes   = &codedError{proto.CodeNotSupported, "the runtime of this node has no volumes: they need Firecracker"}

	errVolumeFork     = &codedError{proto.CodeNotSupported, "a sandbox with a volume can't be forked: only one sandbox at a time may write a volume"}
	errVolumeSnapshot = &codedError{proto.CodeNotSupported, "a sandbox with a volume can be saved only with root_only: its memory has the state of the volume, which goes on. The snapshot doesn't have the files of the volume"}
	errVolumeRestore  = &codedError{proto.CodeNotSupported, "a snapshot can't be restored in the place of a sandbox with a volume: delete the sandbox, and create one from the snapshot with the volume"}
	errVolumeMemory   = &codedError{proto.CodeNotSupported, "a sandbox from a snapshot with memory can't have a volume: use one saved with root_only"}
)

const (
	// volumeTimeout is for the guest: mounting may have to replay a journal.
	volumeTimeout = time.Minute
	// volumeSyncTimeout bounds what a pause or a delete waits.
	volumeSyncTimeout = 10 * time.Second
	// makeVolumeTimeout is for mkfs.
	makeVolumeTimeout = 2 * time.Minute
)

func (n *Node) volumeKeeper() (runtime.VolumeKeeper, error) {
	if k, ok := n.cfg.Runtime.(runtime.VolumeKeeper); ok {
		return k, nil
	}
	return nil, errNoVolumes
}

// features are what this node tells the gateway it can do.
func (n *Node) features() []string {
	if _, err := n.volumeKeeper(); err != nil {
		return proto.NodeFeatures
	}
	return append(proto.NodeFeatures[:len(proto.NodeFeatures):len(proto.NodeFeatures)], proto.NodeFeatureVolumes)
}

// volumeError is what the client may know of an error of the runtime.
func volumeError(err error) error {
	switch {
	case errors.Is(err, runtime.ErrVolumeInUse):
		return errVolumeInUse
	case errors.Is(err, runtime.ErrNoVolume):
		return conflictError("the volume is not on this node")
	case errors.Is(err, runtime.ErrNoMkfs):
		return publicError("the server has no mkfs.ext4, which makes the disk of a volume: its operator can install e2fsprogs")
	}
	return err
}

// CreateVolume makes an empty volume. Nothing is reserved for it: the file grows
// as it is written.
func (n *Node) CreateVolume(ctx context.Context, req proto.NodeVolumeRequest) error {
	k, err := n.volumeKeeper()
	if err != nil {
		return err
	}
	if !validRecordID(req.ID) {
		return publicError("bad volume id")
	}
	if err := n.checkVolumeSize(req.SizeMiB); err != nil {
		return err
	}
	if err := n.diskRoomFor("a volume", 0); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, makeVolumeTimeout)
	defer cancel()
	return volumeError(k.CreateVolume(ctx, req.ID, req.SizeMiB))
}

// GrowVolume makes a volume that no sandbox has at least this big.
func (n *Node) GrowVolume(id string, sizeMiB int) error {
	k, err := n.volumeKeeper()
	if err != nil {
		return err
	}
	if err := n.checkVolumeSize(sizeMiB); err != nil {
		return err
	}
	return volumeError(k.GrowVolume(id, sizeMiB))
}

// DeleteVolume removes a volume that no sandbox has. One that is gone already is
// no error.
func (n *Node) DeleteVolume(id string) error {
	k, err := n.volumeKeeper()
	if err != nil {
		return err
	}
	if err := k.DeleteVolume(id); err != nil {
		return volumeError(err)
	}
	n.log.Info("volume deleted", "volume", id)
	return nil
}

func (n *Node) checkVolumeSize(mib int) error {
	if mib < proto.MinVolumeMiB || mib > proto.MaxVolumeMiB {
		return &sizeError{fmt.Sprintf("size_mib must be from %d to %d", proto.MinVolumeMiB, proto.MaxVolumeMiB)}
	}
	rt, ok := n.cfg.Runtime.(runtime.Roomer)
	if !ok {
		return nil
	}
	room, err := rt.Room()
	if err != nil {
		return err
	}
	if all := room.TotalDisk >> 20; all > 0 && int64(mib) > all {
		return &sizeError{fmt.Sprintf("the disk of the server has %d MiB: it can't give a volume %d", all, mib)}
	}
	return nil
}

func (n *Node) volumeRoutes(mux *http.ServeMux) {
	done := func(w http.ResponseWriter, r *http.Request, err error) {
		if err != nil {
			n.reply(w, r, nil, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	mux.HandleFunc("POST /internal/v1/volumes", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeVolumeRequest
		if readBody(w, r, 1<<10, &req) {
			done(w, r, n.CreateVolume(r.Context(), req))
		}
	})
	mux.HandleFunc("PATCH /internal/v1/volumes/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req proto.NodeVolumeRequest
		if readBody(w, r, 1<<10, &req) {
			done(w, r, n.GrowVolume(r.PathValue("id"), req.SizeMiB))
		}
	})
	mux.HandleFunc("DELETE /internal/v1/volumes/{id}", func(w http.ResponseWriter, r *http.Request) {
		done(w, r, n.DeleteVolume(r.PathValue("id")))
	})
}

// ---- in a sandbox ----

// takeVolumes checks the volumes of a request.
func (n *Node) takeVolumes(asked []proto.VolumeMount) ([]runtime.Volume, error) {
	if len(asked) == 0 {
		return nil, nil
	}
	if _, err := n.volumeKeeper(); err != nil {
		return nil, err
	}
	if len(asked) > proto.MaxSandboxVolumes {
		return nil, publicError(fmt.Sprintf("a sandbox can have %d volume", proto.MaxSandboxVolumes))
	}
	var out []runtime.Volume
	for _, v := range asked {
		if !validRecordID(v.Volume) {
			return nil, publicError("bad volume id")
		}
		if err := proto.CheckVolumePath(v.Path); err != nil {
			return nil, publicError("the path of a volume: " + err.Error())
		}
		out = append(out, runtime.Volume{ID: v.Volume, Path: v.Path})
	}
	return out, nil
}

// mountVolumes has the guest of e mount its volumes. It is no error when they are
// mounted already.
func (n *Node) mountVolumes(ctx context.Context, e *entry) error {
	return e.eachVolume(ctx, volumeTimeout, "mounted", e.guestCli.MountVolume)
}

// unmountVolumes has the guest of e give up its volumes. Its programs have to be
// stopped.
func (n *Node) unmountVolumes(ctx context.Context, e *entry) error {
	return e.eachVolume(ctx, volumeTimeout, "unmounted", e.guestCli.UnmountVolume)
}

func (e *entry) eachVolume(ctx context.Context, limit time.Duration, done string, do func(context.Context, string) error) error {
	for _, v := range e.spec.Volumes {
		vctx, cancel := context.WithTimeout(ctx, limit)
		err := do(vctx, v.Path)
		cancel()
		var se *guest.StatusError
		switch {
		case err == nil:
		case errors.As(err, &se) && se.Code == http.StatusNotFound:
			return publicError(fmt.Sprintf("the image of the template %q is too old for volumes: build and install it again", e.spec.Template))
		case errors.As(err, &se): // the guest is the client's own
			return publicError("the volume could not be " + done + ": " + brief(se.Message))
		default:
			return fmt.Errorf("node: the volume could not be %s: %w", done, err)
		}
	}
	return nil
}

// syncVolumes has a running guest write what it has in memory of its volumes, for
// a VM that is about to stand still or go. What a program did not sync could be
// lost otherwise, as when a machine loses power. Caller holds e.op.
func (n *Node) syncVolumes(ctx context.Context, e *entry) {
	if len(e.spec.Volumes) == 0 || e.state.get() != proto.StateRunning {
		return
	}
	if err := e.eachVolume(ctx, volumeSyncTimeout, "synced", e.guestCli.SyncVolume); err != nil {
		n.log.Warn("the last writes to a volume may be lost", "sandbox", e.id, "err", err)
	}
}

// resettle puts e, whose programs were stopped for a new system that didn't take
// its place, back to work: its volumes and then its services. free says that
// nothing is left of the new system; else that may write to the volumes.
func (n *Node) resettle(e *entry, free bool) {
	if len(e.spec.Volumes) > 0 {
		err := errors.New("the VM that has it by now can't be destroyed")
		if free {
			ctx, cancel := detach(context.Background())
			err = n.mountVolumes(ctx, e)
			cancel()
		}
		if err != nil {
			// Its services would write next to the volume, on the root disk.
			n.log.Error("a sandbox is without its volume, and its services stay stopped: delete it and create another with the volume", "sandbox", e.id, "err", err)
			return
		}
	}
	n.startServices(e)
}

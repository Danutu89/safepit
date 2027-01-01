package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"

	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/oci"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

const errImageSize = publicError("bad size for the files of an image")

// maxImageFiles is far more than a big image has.
const maxImageFiles = 1_000_000

const (
	errImportsBusy = publicError("the server is busy with other imports: try again later")
	errImportSlow  = publicError("it took too long")
)

// ImportSnapshot makes a named snapshot out of a public image, when it is its
// turn (see imports). The registry is somebody's word: it is reached under the
// rules of a sandbox that may go anywhere, so not on the node itself nor, by
// default, on its network.
func (n *Node) ImportSnapshot(ctx context.Context, id string, req proto.NodeImportRequest) (*proto.NodeSnapshot, error) {
	s, err := n.saver()
	if err != nil {
		return nil, err
	}
	prefix, err := namedPrefix(id)
	if err != nil {
		return nil, err
	}
	ref, err := oci.ParseRef(req.Image)
	if err != nil {
		return nil, publicError(err.Error())
	}
	limit := cmp.Or(req.DiskMiB, proto.DefaultDiskMiB)
	if limit < 0 || limit > proto.MaxDiskMiB {
		return nil, errImageSize
	}
	wait, cancel := context.WithTimeout(ctx, importWait)
	turn, err := n.imports.enter(wait, req.Owner)
	cancel()
	if err != nil {
		return nil, cmp.Or(ctx.Err(), error(errImportsBusy))
	}
	defer n.imports.leave(turn)
	own, cancel := context.WithTimeout(ctx, importTime)
	defer cancel()
	res, err := n.importImage(own, turn, s, id, prefix, ref, limit, req)
	if err != nil && ctx.Err() == nil && own.Err() != nil {
		err = errImportSlow
	}
	return res, err
}

func (n *Node) importImage(ctx context.Context, turn *importTurn, s runtime.Saver, id, prefix string, ref oci.Ref, limit int, req proto.NodeImportRequest) (*proto.NodeSnapshot, error) {
	if n.workDir != "" {
		if err := os.MkdirAll(n.workDir, 0o700); err != nil {
			return nil, err
		}
	}
	work, err := os.MkdirTemp(n.workDir, "image-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := os.RemoveAll(work); err != nil {
			n.log.WarnContext(ctx, "an imported image is still on the disk", "dir", work, "err", err)
		}
	}()
	root, layers := filepath.Join(work, "rootfs"), filepath.Join(work, "layers")
	if err := errors.Join(os.Mkdir(root, 0o755), os.Mkdir(layers, 0o700)); err != nil {
		return nil, err
	}

	out := egress.New(id, &proto.EgressPolicy{AllowDomains: []string{"*"}})
	n.limitProxy(out)
	defer out.Close()
	client := oci.NewClient(out.DialContext)
	defer client.CloseIdleConnections()
	puller := oci.Puller{
		Client: client, Arch: goruntime.GOARCH,
		Limits: oci.Limits{Bytes: int64(limit) << 20, Files: maxImageFiles},
		Room:   func() error { return n.diskRoomFor("an import", 0) },
		Take: func(ctx context.Context, size int64) (func(int64), error) {
			return n.imports.take(ctx, turn, size, func(all int64) error { return n.diskRoomFor("an import", all) })
		},
		Turn: n.imports.write,
	}
	img, err := puller.Pull(ctx, ref, root, layers)
	if err != nil {
		return nil, importError(err)
	}
	spec := runtime.Spec{ID: id, Template: req.Template, DiskMiB: req.DiskMiB}
	store, err := n.storeToWrite(req.Key, prefix)
	if err != nil {
		return nil, err
	}
	m, err := n.saveTree(ctx, s, root, spec, store, prefix, img.Bytes)
	if err != nil {
		n.cleanupPrefix(n.cfg.Snapshots, prefix)
		if errors.Is(err, runtime.ErrDiskTooSmall) {
			err = publicError(fmt.Sprintf("disk_mib: the files of the image don't fit in %d MiB", req.DiskMiB))
		}
		return nil, importError(err)
	}
	res, err := n.saved(ctx, m, spec, prefix)
	if err != nil {
		return nil, err
	}
	res.Digest, res.Env = img.Digest, map[string]string{}
	for _, kv := range img.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			res.Env[k] = v
		}
	}
	n.log.InfoContext(ctx, "image imported", "snapshot", id, "image", ref.String(), "digest", img.Digest, "bytes", res.SizeBytes)
	return res, nil
}

// saveTree writes the second copy of an image, whose files have size bytes.
func (n *Node) saveTree(ctx context.Context, s runtime.Saver, root string, spec runtime.Spec, store snapshot.SnapshotStore, prefix string, size int64) (*snapshot.Manifest, error) {
	done, err := n.imports.write(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	defer n.imports.hold(size)(size)
	return s.SaveTree(ctx, root, spec, store, prefix)
}

// importError lets the client see what is wrong with an image.
func importError(err error) error {
	var bad *oci.Error
	switch {
	case errors.As(err, &bad):
		return publicError(bad.Error())
	case errors.Is(err, runtime.ErrNoMkfs):
		return publicError("the server has no mkfs.ext4, which makes the disk of an image: its operator can install e2fsprogs")
	}
	return err
}

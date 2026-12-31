package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/ext4"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// Save implements Saver. With a store that is not on this disk the VM runs again
// once its disk is copied here, and not only once everything is sent.
func (f *Firecracker) Save(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string, opt SaveOptions) (_ *snapshot.Manifest, err error) {
	if opt.Done != nil {
		opt.Done = sync.OnceFunc(opt.Done)
		defer opt.Done()
	}
	in, api, err := f.apiFor(id)
	if err != nil {
		return nil, err
	}
	defer api.close()
	l := in.layout

	// Once: after Done they may be those of the next snapshot.
	remove := sync.OnceFunc(func() { removeSnapshot(l) })
	thaw := func() error { return nil }
	defer func() { err = errors.Join(err, thaw()) }()
	if opt.RootOnly {
		resume, err := f.stop(ctx, in, api)
		thaw = sync.OnceValue(resume)
		if err != nil {
			return nil, err
		}
	} else {
		defer f.roomForMemoryFile(in)()
		defer remove()
		resume, err := f.freeze(ctx, in, api)
		thaw = sync.OnceValue(resume)
		if err != nil {
			return nil, err
		}
	}

	files := map[string]*os.File{}
	defer func() {
		for _, fh := range files {
			fh.Close()
		}
	}()
	m := f.manifest(in, prefix)
	m.Parts, m.RootOnly = map[string]string{}, opt.RootOnly
	for _, u := range snapshotFiles(l) {
		if opt.RootOnly && u.part != "rootfs" {
			continue
		}
		fh, err := openRegular(u.path)
		if err != nil {
			return nil, fmt.Errorf("runtime/firecracker: save %s: %w", u.part, err)
		}
		files[u.part] = fh
	}
	// The disk that the sandbox has, as DiskMiB tells the node, and not what it
	// asked for: it may have grown, and a big image is more than was asked for.
	st, err := files["rootfs"].Stat()
	if err != nil {
		return nil, err
	}
	m.DiskMiB = int(st.Size() >> 20)
	if _, here := store.(snapshot.Linker); !here {
		disk, err := ownCopy(l.sandboxDir, files["rootfs"])
		if err != nil {
			return nil, fmt.Errorf("runtime/firecracker: save: copy the disk: %w", err)
		}
		files["rootfs"].Close()
		files["rootfs"] = disk
		remove()
		if err := thaw(); err != nil {
			return nil, err
		}
		if opt.Done != nil {
			opt.Done()
		}
	}
	for _, part := range []string{"mem", "vmstate", "rootfs"} {
		fh := files[part]
		if fh == nil {
			continue
		}
		var blocks snapshot.BlockOptions
		if part == "rootfs" && !in.spec.NoTemplate {
			blocks.Base = f.templateRootfs(in.spec)
		}
		if _, err := snapshot.PutFile(ctx, store, m, prefix, part, fh, blocks); err != nil {
			return nil, fmt.Errorf("runtime/firecracker: store %s: %w", part, err)
		}
	}
	return m, snapshot.PutManifest(ctx, store, prefix, m)
}

// ownCopy copies a disk to a file without a name, for this process alone.
func ownCopy(dir string, src *os.File) (*os.File, error) {
	out, err := os.CreateTemp(dir, ".save-*")
	if err != nil {
		return nil, err
	}
	err = os.Remove(out.Name())
	if err == nil {
		_, err = snapshot.CopyFile(out, src)
	}
	if err == nil {
		_, err = out.Seek(0, 0)
	}
	if err != nil {
		out.Close()
		return nil, err
	}
	return out, nil
}

// bootFrom boots a sandbox from the disk of a root-only snapshot.
func (f *Firecracker) bootFrom(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error) {
	key := m.Part("rootfs")
	if key == "" {
		return nil, errors.New("runtime/firecracker: manifest is missing rootfs")
	}
	if !m.NoTemplate {
		snapshot.HintBase(store, f.templateRootfs(spec))
	}
	return f.bootDisk(ctx, spec, false, func(l fcLayout) error {
		if lp, ok := store.(snapshot.LocalPather); ok {
			if p, err := lp.LocalPath(key); err == nil && p != "" {
				// One that is gone by now was evicted: it is read from the store.
				if err := cloneOrCopy(p, l.hostPath("rootfs.ext4")); !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
		}
		return f.fetchFile(ctx, store, key, l, spec.ID, "rootfs.ext4")
	})
}

// SaveTree implements Saver, with mkfs.ext4: nothing is mounted.
func (f *Firecracker) SaveTree(ctx context.Context, dir string, spec Spec, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	mkfs, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		return nil, ErrNoMkfs
	}
	if err := f.withAgent(spec, func(agent, init io.Reader) error { return completeSystem(dir, agent, init) }); err != nil {
		return nil, err
	}
	used, files, err := treeSize(dir)
	if err != nil {
		return nil, err
	}
	// Room for the tables of the file system and for a little more: a sandbox
	// that asks for more has it grown when it boots.
	size := max(used+used/4+int64(files)*512+(64<<20), 1<<30) >> 20 << 20
	least := int64(spec.DiskMiB) << 20
	tight := least > 0 && least < size
	if tight {
		if size = least; used >= size {
			return nil, ErrDiskTooSmall
		}
	}
	img, err := os.CreateTemp(filepath.Dir(dir), "rootfs-*.ext4")
	if err != nil {
		return nil, err
	}
	defer os.Remove(img.Name())
	defer img.Close()
	if err := img.Truncate(size); err != nil {
		return nil, err
	}
	// An inode for every 16 KiB is the default, too few for many small files.
	inodes := max(int64(files)*5/4+1024, size>>14)
	cmd := exec.CommandContext(ctx, mkfs, "-q", "-F", "-L", "safepit", "-b", "4096", "-N", fmt.Sprint(inodes),
		"-E", "lazy_itable_init=0,lazy_journal_init=0", "-d", dir, img.Name())
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		err = fmt.Errorf("runtime/firecracker: mkfs.ext4: %w: %s", err, strings.TrimSpace(out.String()))
		if tight && ctx.Err() == nil {
			err = fmt.Errorf("%w: %w", ErrDiskTooSmall, err)
		}
		return nil, err
	}
	m := &snapshot.Manifest{Runtime: f.Name(), Template: templateName(spec), CreatedAt: time.Now().UTC(), DiskMiB: int(size >> 20),
		RootOnly: true, NoTemplate: true}
	if _, err := snapshot.PutFile(ctx, store, m, prefix, "rootfs", img, snapshot.BlockOptions{}); err != nil {
		return nil, fmt.Errorf("runtime/firecracker: store the image: %w", err)
	}
	return m, snapshot.PutManifest(ctx, store, prefix, m)
}

// withAgent reads the guest-agent in the image of the template, and its init, which
// is nil in one made before there was any.
func (f *Firecracker) withAgent(spec Spec, use func(agent, init io.Reader) error) error {
	fh, err := os.Open(f.templateRootfs(spec))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("runtime/firecracker: %w: %w", &NoTemplateError{templateName(spec)}, err)
	}
	if err != nil {
		return err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return err
	}
	img, err := ext4.Open(fh, st.Size())
	if err != nil {
		return fmt.Errorf("runtime/firecracker: the image of the template: %w", err)
	}
	agent, err := img.Open(guestAgentPath)
	if err != nil {
		return fmt.Errorf("runtime/firecracker: the guest-agent of the template: %w", err)
	}
	init, err := img.Open(guestInitPath)
	if errors.Is(err, fs.ErrNotExist) {
		return use(agent, nil)
	}
	if err != nil {
		return fmt.Errorf("runtime/firecracker: the init of the template: %w", err)
	}
	return use(agent, init)
}

// ErrNoMkfs is a node that can't make the disk of an image.
var ErrNoMkfs = errors.New("mkfs.ext4 is not installed on the node (package e2fsprogs)")

// ErrDiskTooSmall is an image whose files don't fit in Spec.DiskMiB.
var ErrDiskTooSmall = errors.New("the files don't fit in a disk of that size")

// treeSize is the disk that the files under dir take, and their number.
func treeSize(dir string) (bytes int64, files int, err error) {
	err = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		files++
		if fi.Mode().IsRegular() || fi.IsDir() {
			bytes += (fi.Size() + 4095) &^ 4095
		}
		return nil
	})
	return bytes, files, err
}

// SnapshotFiles implements Saver: it reads the file system of the disk.
func (f *Firecracker) SnapshotFiles(ctx context.Context, store snapshot.SnapshotStore, m *snapshot.Manifest, dir string, limit int) ([]proto.FileEntry, error) {
	if !m.NoTemplate {
		snapshot.HintBase(store, f.templateRootfs(Spec{Template: m.Template}))
	}
	disk, err := snapshot.OpenPart(ctx, store, m.Part("rootfs"))
	if err != nil {
		return nil, err
	}
	defer disk.Close()
	fsys, err := ext4.Open(disk, disk.Size())
	if err != nil {
		return nil, err
	}
	l, err := fsys.ReadDir(dir, limit)
	switch {
	case errors.Is(err, ext4.ErrTooMany):
		return nil, ErrTooManyFiles
	case errors.Is(err, ext4.ErrNotDir):
		return nil, ErrNotDir
	case err != nil:
		return nil, err
	}
	out := make([]proto.FileEntry, 0, len(l))
	for _, i := range l {
		out = append(out, proto.FileEntry{Name: i.Name, Path: i.Path, Size: i.Size, Mode: i.Mode.String(), IsDir: i.Mode.IsDir(), ModTime: i.ModTime})
	}
	slices.SortFunc(out, func(a, b proto.FileEntry) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

var _ Saver = (*Firecracker)(nil)

package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// Ready disks.
//
// Every sandbox has its own copy of the template's disk. Where the file system
// has reflinks (XFS, btrfs) a copy costs nothing. Elsewhere (ext4) it is all
// the data of the template: several creates at once write gigabytes, and then
// all of them wait for the machine's disk to take that before their rows in the
// database are safe. So the node makes some copies when nothing starts. A
// create takes one away for good: a disk that a sandbox had never comes back. So
// does a fork, which then writes only what its source had changed.
//
// Making one must not slow down the sandboxes that run. It is written in small
// pieces, each put on the machine's disk before the next, with most of the time
// left to others (restMultiple), and it waits while sandboxes start.

const (
	readyDiskPrefix = "disk-"
	// maxReadyDisks on a node, for all templates, and at most a tenth of the free
	// space (hasDiskRoom).
	maxReadyDisks = 8
	// readyDiskPause without a create before the node makes one.
	readyDiskPause = time.Second
	// A template not used for this long gives its disks up to others.
	readyDiskUnused = 10 * time.Minute
	// restMultiple of the time a piece took is the pause after it.
	restMultiple = 4
)

// openDisks starts making disks, if the file system needs them.
func (f *Firecracker) openDisks() {
	w := &f.warm
	if snapshot.HasReflinks(f.warmDir()) {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.created, w.stopDisks = make(chan struct{}, 1), cancel
	if w.pause == 0 {
		w.pause = readyDiskPause
	}
	w.diskLoop.Add(1)
	go func() {
		defer w.diskLoop.Done()
		idle := time.NewTimer(w.pause)
		defer idle.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-w.created:
				idle.Reset(w.pause)
			case <-idle.C:
				if f.addDisk(ctx) {
					idle.Reset(0)
				}
			}
		}
	}()
}

// sawCreate puts off the next disk. There may be no one making them.
func (w *fcWarm) sawCreate() {
	w.lastSeen.Store(time.Now().UnixNano())
	select {
	case w.created <- struct{}{}:
	default:
	}
}

// readDisks lists the disks a previous node made, and removes those that are not
// whole. Those of before the machine started are removed too: when it lost
// power, a disk that a sandbox had just taken, and written, may have its old
// name again.
func readDisks(dir, boot string, size int64) (disks []string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), readyDiskPrefix) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		info, err := e.Info()
		if err != nil || strings.HasSuffix(path, ".tmp") || !strings.HasPrefix(e.Name(), readyDiskPrefix+boot+"-") || !info.Mode().IsRegular() || info.Size() != size {
			_ = os.Remove(path)
			continue
		}
		disks = append(disks, path)
	}
	return disks
}

// takeDisk moves a ready disk of the template to dst.
func (f *Firecracker) takeDisk(dir, dst string) bool {
	w := &f.warm
	w.mu.Lock()
	defer w.mu.Unlock()
	t := w.templates[filepath.Base(dir)]
	if t == nil || len(t.disks) == 0 {
		return false
	}
	disk := t.disks[len(t.disks)-1]
	t.disks = t.disks[:len(t.disks)-1]
	return os.Rename(disk, dst) == nil
}

// readyDisk gives a new sandbox a ready disk of its template, and base, which
// has the same content, to compare src with. Without one both are nil.
func (f *Firecracker) readyDisk(l fcLayout, spec Spec, src *os.File) (disk, base *os.File, err error) {
	key, err := f.warmKey(spec)
	if err != nil {
		return nil, nil, nil // the template is gone, its sandboxes are not
	}
	dir := filepath.Join(f.warmDir(), key)
	base, err = os.Open(filepath.Join(dir, "rootfs.ext4"))
	if err != nil {
		return nil, nil, nil
	}
	defer func() {
		if disk == nil {
			base.Close()
			base = nil
		}
	}()
	if !sameSize(src, base) || !f.takeDisk(dir, l.hostPath("rootfs.ext4")) {
		return nil, base, nil
	}
	f.warm.sawCreate()
	// Opened before a VMM may write it.
	if disk, err = os.OpenFile(l.hostPath("rootfs.ext4"), os.O_WRONLY, 0); err != nil {
		return nil, base, err
	}
	if err = f.giveToVMM(l, spec.ID, "rootfs.ext4"); err != nil {
		disk.Close()
		return nil, base, err
	}
	return disk, base, nil
}

func sameSize(a, b *os.File) bool {
	x, err := a.Stat()
	if err != nil {
		return false
	}
	y, err := b.Stat()
	return err == nil && x.Size() == y.Size()
}

// addDisk makes one disk for the template used last, and reports whether there
// may be more to make.
func (f *Firecracker) addDisk(ctx context.Context) bool {
	w := &f.warm
	w.mu.Lock()
	var key string
	var t *fcTemplate
	total := 0
	for k, o := range w.templates {
		if o.ready && (t == nil || o.used.After(t.used)) {
			key, t = k, o
		}
	}
	for _, o := range w.templates {
		if o != t && time.Since(o.used) > readyDiskUnused {
			dropDisks(o)
		}
		total += len(o.disks)
	}
	if t == nil || total >= maxReadyDisks {
		w.mu.Unlock()
		return false
	}
	w.mu.Unlock()
	return f.addDiskOf(ctx, key, t, total)
}

// addDiskOf makes one disk for a template, next to the held ones of all.
func (f *Firecracker) addDiskOf(ctx context.Context, key string, t *fcTemplate, held int) bool {
	w := &f.warm
	w.mu.Lock()
	w.disks++
	dir := filepath.Join(f.warmDir(), key)
	dst := filepath.Join(dir, fmt.Sprintf("%s%s-%d-%d", readyDiskPrefix, w.boot, w.opened.UnixNano(), w.disks))
	pause := w.pause
	w.mu.Unlock()

	quiet := func() error {
		for {
			left := pause - time.Since(time.Unix(0, w.lastSeen.Load()))
			if left <= 0 {
				return ctx.Err()
			}
			if err := sleep(ctx, left); err != nil {
				return err
			}
		}
	}
	ok, err := makeDisk(ctx, filepath.Join(dir, "rootfs.ext4"), dst, held, quiet)
	w.mu.Lock()
	defer w.mu.Unlock()
	if !t.ready { // removed meanwhile, with its directory
		return false
	}
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "no disk made ready for the next sandboxes", "err", err)
		}
		return false
	}
	if ok {
		t.disks = append(t.disks, dst)
	}
	return ok
}

func dropDisks(t *fcTemplate) {
	for _, d := range t.disks {
		_ = os.Remove(d)
	}
	t.disks = nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// makeDisk copies src to dst if there is room next to the held disks. The copy
// is on the machine's disk when it gets its name: nobody waits for it later, and
// a crash leaves none that is damaged.
func makeDisk(ctx context.Context, src, dst string, held int, quiet func() error) (made bool, err error) {
	in, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	if !hasDiskRoom(in, int64(held)) {
		return false, nil
	}
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	from := time.Now()
	err = snapshot.CopyInPieces(out, in, func() error {
		if err := out.Sync(); err != nil {
			return err
		}
		if err := sleep(ctx, restMultiple*time.Since(from)); err != nil {
			return err
		}
		err := quiet()
		from = time.Now()
		return err
	})
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close(), ctx.Err()); err == nil {
		err = cmp.Or(os.Rename(tmp, dst), syncDir(filepath.Dir(dst)))
	}
	if err != nil {
		if rmErr := os.Remove(tmp); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
		return false, err
	}
	return true, nil
}

// hasDiskRoom reports whether held copies of disk and one more take at most a
// tenth of what is free without them.
func hasDiskRoom(disk *os.File, held int64) bool {
	var st unix.Stat_t
	var fst unix.Statfs_t
	if unix.Fstat(int(disk.Fd()), &st) != nil || unix.Fstatfs(int(disk.Fd()), &fst) != nil {
		return false
	}
	size := st.Blocks * 512
	free := int64(fst.Bavail) * int64(fst.Bsize)
	return (held+1)*size <= (free+held*size)/10
}

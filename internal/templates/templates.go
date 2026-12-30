// Package templates installs the files of a template on a server while it runs:
// what `sp template pull` does once it knows where the archive is.
//
// Nothing that sandboxes start from changes until all of it is ready next to its
// final place, on the same disk. Then one rename puts it there, so a create sees
// the old template or the new one.
package templates

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/oci"
)

// The runtimes that start sandboxes from files on the disk.
const (
	Firecracker = "firecracker" // <data-dir>/templates/<name>/rootfs.ext4
	GVisor      = "gvisor"      // <data-dir>/templates/<name>/rootfs/
)

const (
	agentPath = "/sbin/guest-agent"
	// spare is what stays free on the disk, which is that of the sandboxes.
	spare = 1 << 30
	// maxBytes and maxFiles are far more than a template has.
	maxBytes = 64 << 30
	maxFiles = 2_000_000

	stagePrefix = ".pull-"
	nextName    = ".next"
	oldPrefix   = ".old-"
	recordName  = "pulled.json"
)

// The name is a directory: it has no slash, and what begins with a dot is ours.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)

// NameRule says what ValidName takes.
const NameRule = "1 to 63 lowercase letters, digits, dots and dashes, beginning with a letter or a digit"

// ValidName reports whether a template can have that name.
func ValidName(name string) bool { return namePattern.MatchString(name) }

// diskGiB is the size of the ext4 image, as in scripts/build-rootfs.sh. A
// sandbox with a larger disk has it grown.
var diskGiB = map[string]int64{"coding-agent": 8, "navi": 16, "desktop": 12, "t3os": 12, "docker": 4, "github-runner": 8}

// Dir is the templates of a data directory, held by one process at a time.
type Dir struct {
	data, path string
	lock       *os.File
	free       func(dir string) (int64, error)
	mkfs       func(ctx context.Context, args ...string) error
}

// Open takes the templates of a data directory, and removes what a process that
// died left of its work.
func Open(dataDir string) (*Dir, error) {
	data, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(data); errors.Is(err, fs.ErrNotExist) || err == nil && !st.IsDir() {
		return nil, fmt.Errorf("%s is not the data directory of a server: name it with --data-dir (/var/lib/safepit after selfhost.sh, /var/lib/safepit-node on a node that joined)", data)
	} else if err != nil {
		return nil, err
	}
	d := &Dir{data: data, path: filepath.Join(data, "templates"), free: freeBytes, mkfs: runMkfs}
	if err := os.Mkdir(d.path, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	d.lock, err = os.OpenFile(filepath.Join(d.path, ".lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(d.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		d.lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another sp template command works in %s: wait for it to end", d.path)
		}
		return nil, fmt.Errorf("lock %s: %w", d.path, err)
	}
	left, err := filepath.Glob(filepath.Join(d.path, stagePrefix+"*"))
	for _, p := range left {
		err = errors.Join(err, os.RemoveAll(p))
	}
	if err != nil {
		d.lock.Close()
		return nil, err
	}
	return d, nil
}

// Close lets another process in.
func (d *Dir) Close() error { return d.lock.Close() }

func freeBytes(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// room fails when need bytes more would not leave the spare ones.
func (d *Dir) room(need int64) error {
	free, err := d.free(d.path)
	if err != nil {
		return err
	}
	if free < need+spare {
		return fmt.Errorf("the disk of %s has %d MiB free, and this needs %d MiB more than the %d MiB that stay free for the sandboxes",
			d.path, free>>20, max(need, 1<<20)>>20, spare>>20)
	}
	return nil
}

// --- what is installed ---------------------------------------------------------

// State is what is known about an installed template.
type State struct {
	Installed bool
	// Sum is the checksum of the archive that Install made it of. It is empty
	// for files that something else put there, or changed since.
	Sum string
	// Selfhost is a template that scripts/selfhost.sh installed and upgrades.
	Selfhost bool
}

// record is what Install writes next to a template.
type record struct {
	Runtime string `json:"runtime"`
	Sum     string `json:"sha256"`
	File    string `json:"file"` // see identity
}

// root is what a runtime starts a template from.
func (d *Dir) root(name, runtime string) string {
	if runtime == GVisor {
		return filepath.Join(d.path, name, "rootfs")
	}
	return filepath.Join(d.path, name, "rootfs.ext4")
}

// identity tells a file or a directory from another one put in its place.
func identity(path string) (string, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	var ino uint64
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		ino = s.Ino
	}
	return fmt.Sprintf("%d %d %d", ino, st.Size(), st.ModTime().UnixNano()), nil
}

// State says what is there of a template for a runtime.
func (d *Dir) State(name, runtime string) (State, error) {
	var s State
	id, err := identity(d.root(name, runtime))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	s.Installed = true
	if b, err := os.ReadFile(filepath.Join(d.data, "selfhost", "template-"+name+"-"+runtime)); err == nil {
		s.Selfhost = len(bytes.TrimSpace(b)) > 0
	}
	var r record
	if b, err := os.ReadFile(filepath.Join(d.path, name, recordName)); err == nil && json.Unmarshal(b, &r) == nil &&
		r.Runtime == runtime && r.File == id {
		s.Sum = r.Sum
	}
	return s, nil
}

// --- the archive ---------------------------------------------------------------

// Archive is a file for a download, on the disk of the templates. It has no
// name, so nothing of it is left when the process ends.
type Archive struct {
	d     *Dir
	file  *os.File
	hash  hash.Hash
	since int64
}

// NewArchive makes an empty one.
func (d *Dir) NewArchive() (*Archive, error) {
	if err := d.room(0); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(d.path, stagePrefix+"*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	return &Archive{d: d, file: f, hash: sha256.New()}, nil
}

func (a *Archive) Write(p []byte) (int, error) {
	if a.since += int64(len(p)); a.since >= 64<<20 {
		a.since = 0
		if err := a.d.room(0); err != nil {
			return 0, err
		}
	}
	n, err := a.file.Write(p)
	a.hash.Write(p[:n])
	return n, err
}

// Sum is the SHA-256 of what was written, in hex.
func (a *Archive) Sum() string { return hex.EncodeToString(a.hash.Sum(nil)) }

// Close drops the file.
func (a *Archive) Close() error { return a.file.Close() }

// --- installing ----------------------------------------------------------------

// Template is one to install.
type Template struct {
	Name    string
	Runtime string // Firecracker or GVisor
	Arch    string // as in GOARCH: that of the programs in it
	Sum     string // that the archive must have
	// Agent, when it is set, checks the guest-agent of the archive.
	Agent func(io.Reader) error
	// Progress, when it is set, is told what comes next.
	Progress func(string)
}

// CheckTools fails when a runtime's templates can't be made on this machine.
func CheckTools(runtime string) error {
	if runtime == Firecracker {
		_, err := mkfsPath()
		return err
	}
	return nil
}

func mkfsPath() (string, error) {
	if p, err := exec.LookPath("mkfs.ext4"); err == nil {
		return p, nil
	}
	// Not in the PATH of every root.
	for _, dir := range []string{"/usr/local/sbin", "/usr/sbin", "/sbin"} {
		if p, err := exec.LookPath(filepath.Join(dir, "mkfs.ext4")); err == nil {
			return p, nil
		}
	}
	return "", errors.New("mkfs.ext4 is missing, which makes the disk image of a template: install the package e2fsprogs")
}

func runMkfs(ctx context.Context, args ...string) error {
	mkfs, err := mkfsPath()
	if err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, mkfs, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mkfs.ext4 could not make the image: %w: %s", errors.Join(err, ctx.Err()), strings.TrimSpace(string(out)))
	}
	return nil
}

// Install puts the template of an archive in the place of the one that is there,
// if any, and closes the archive. When it fails, nothing changed. The sandboxes
// that exist are not touched: with Firecracker each has its own disk, and with
// gVisor the files they run on stay (inUse) under another name.
func (d *Dir) Install(ctx context.Context, a *Archive, t Template) (inUse bool, err error) {
	defer a.Close()
	if !ValidName(t.Name) || t.Runtime != Firecracker && t.Runtime != GVisor {
		return false, fmt.Errorf("no template %q for the runtime %q", t.Name, t.Runtime)
	}
	if got := a.Sum(); got != t.Sum || t.Sum == "" {
		return false, fmt.Errorf("checksum mismatch: expected %s, got %s", t.Sum, got)
	}
	say := func(s string) {
		if t.Progress != nil {
			t.Progress(s)
		}
	}
	stage, err := os.MkdirTemp(d.path, stagePrefix) // for root alone, until it is ready
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(stage)) }()

	say("unpacking")
	tree := filepath.Join(stage, "tree")
	used, err := d.unpack(ctx, a, t, tree)
	if err != nil {
		return false, err
	}
	a.Close() // its space may be needed
	ready := tree
	if t.Runtime == Firecracker {
		say("making the disk image")
		ready = filepath.Join(stage, "disk")
		if err := d.makeDisk(ctx, t.Name, tree, ready, used); err != nil {
			return false, err
		}
	}
	if err := flush(ready); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return d.put(t, ready)
}

// unpack makes the tree of an archive and checks its guest-agent.
func (d *Dir) unpack(ctx context.Context, a *Archive, t Template, dir string) (used oci.Usage, err error) {
	if _, err := a.file.Seek(0, io.SeekStart); err != nil {
		return used, err
	}
	if err := errors.Join(os.Mkdir(dir, 0o755), os.Chmod(dir, 0o755)); err != nil { // whatever the umask
		return used, err
	}
	tree, err := oci.NewTree(dir)
	if err != nil {
		return used, err
	}
	defer tree.Close()
	used, err = tree.Unpack(ctx, a.file, oci.Limits{Bytes: maxBytes, Files: maxFiles}, func() error { return d.room(0) })
	if err != nil {
		return used, err
	}
	agent, err := tree.Open(agentPath)
	if err != nil {
		return used, fmt.Errorf("the archive is not a template: no %s in it (%w)", agentPath, err)
	}
	defer agent.Close()
	if err := checkMachine(agent, t.Arch); err != nil {
		return used, err
	}
	if t.Agent != nil {
		if _, err := agent.Seek(0, io.SeekStart); err != nil {
			return used, err
		}
		return used, t.Agent(agent)
	}
	return used, nil
}

// checkMachine reads the header of an ELF program.
func checkMachine(r io.Reader, arch string) error {
	head := make([]byte, 20)
	if _, err := io.ReadFull(r, head); err != nil || !bytes.HasPrefix(head, []byte("\x7fELF")) {
		return fmt.Errorf("the archive is not a template: its %s is not a Linux program", agentPath)
	}
	want := map[string]int{"amd64": 62, "arm64": 183}[arch]
	if got := int(head[18]) | int(head[19])<<8; got != want {
		return fmt.Errorf("the template is for another architecture: this server is %s", arch)
	}
	return nil
}

// makeDisk makes the image of a tree, as scripts/build-rootfs.sh does, and
// removes the tree.
func (d *Dir) makeDisk(ctx context.Context, name, tree, img string, used oci.Usage) error {
	if err := d.room(used.Bytes + used.Bytes/16); err != nil {
		return err
	}
	size := max(diskGiB[name], 2) << 30
	// Room for the tables of the file system, and for a little more.
	if least := used.Bytes + used.Bytes/4 + used.Files*512 + 64<<20; least > size {
		size = (least + 1<<30 - 1) >> 30 << 30
	}
	f, err := os.OpenFile(img, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Truncate(size), f.Chmod(0o644), f.Close()); err != nil {
		return err
	}
	label := "safepit-" + name
	args := []string{"-q", "-F", "-L", label[:min(len(label), 16)]} // the longest there is room for
	// An inode for every 16 KiB is the default, too few for many small files.
	if inodes := used.Files*5/4 + 1024; inodes > size>>14 {
		args = append(args, "-N", strconv.FormatInt(inodes, 10))
	}
	if err := d.mkfs(ctx, append(args, "-d", tree, img)...); err != nil {
		return err
	}
	return os.RemoveAll(tree)
}

// put moves what is ready to its place.
func (d *Dir) put(t Template, ready string) (inUse bool, err error) {
	dir, dst := filepath.Join(d.path, t.Name), d.root(t.Name, t.Runtime)
	made := os.Mkdir(dir, 0o755)
	if made != nil && !errors.Is(made, fs.ErrExist) {
		return false, made
	}
	defer func() {
		if err != nil && made == nil {
			_ = os.Remove(dir) // only if it is empty
		}
	}()
	// A link would lead the files somewhere else.
	if st, err := os.Lstat(dir); err != nil {
		return false, err
	} else if !st.IsDir() {
		return false, fmt.Errorf("%s is not a directory (a link?): nothing is installed through it", dir)
	}
	id, err := identity(ready)
	if err != nil {
		return false, err
	}
	rec, err := json.Marshal(record{Runtime: t.Runtime, Sum: t.Sum, File: id})
	if err != nil {
		return false, err
	}
	// The record names the file it is about, so it may come first or last.
	if t.Runtime == Firecracker {
		if err := os.Rename(ready, dst); err != nil {
			return false, err
		}
	} else if err := d.swapTree(dir, dst, ready); err != nil {
		return false, err
	}
	// From here on the template is installed. Without its record it is only
	// downloaded again.
	_ = writeFile(filepath.Join(dir, recordName), append(rec, '\n'))
	_ = flush(dir)
	kept, err := d.Prune(t.Name)
	if err != nil {
		return kept, fmt.Errorf("the template is installed, but the files it replaced are still there: %w", err)
	}
	return kept, nil
}

// swapTree puts a directory at dst, and what was there at .old-<time>.
func (d *Dir) swapTree(dir, dst, ready string) error {
	if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
		return os.Rename(ready, dst)
	} else if err != nil {
		return err
	}
	next := filepath.Join(dir, nextName)
	if err := setAside(dir, next); err != nil {
		return err
	}
	if err := os.Rename(ready, next); err != nil {
		return err
	}
	if err := exchange(next, dst); err != nil {
		return errors.Join(fmt.Errorf("the file system of %s can't swap two directories: %w", dir, err), os.RemoveAll(next))
	}
	return setAside(dir, next)
}

// setAside gives next the name of a replaced directory, with the time: sandboxes
// that started until now may use it. A process that died between the two steps
// of swapTree left it there, before or after the swap.
func setAside(dir, next string) error {
	err := os.Rename(next, filepath.Join(dir, oldPrefix+strconv.FormatInt(time.Now().UnixNano(), 10)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Prune removes the directories of a gVisor template that were replaced and that
// no sandbox runs on any more, and reports whether there are others.
func (d *Dir) Prune(name string) (inUse bool, err error) {
	dir := filepath.Join(d.path, name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		at, ok := strings.CutPrefix(e.Name(), oldPrefix)
		until, perr := strconv.ParseInt(at, 10, 64)
		if !ok || perr != nil {
			continue
		}
		used, uerr := d.startedBefore(name, time.Unix(0, until))
		if uerr != nil || used {
			inUse, err = true, errors.Join(err, uerr)
			continue
		}
		err = errors.Join(err, os.RemoveAll(filepath.Join(dir, e.Name())))
	}
	return inUse, err
}

// Has reports whether something is there under the name of a template.
func (d *Dir) Has(name string) (bool, error) {
	if !ValidName(name) {
		return false, fmt.Errorf("%q is not a name of a template: %s", name, NameRule)
	}
	_, err := os.Lstat(filepath.Join(d.path, name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// CheckUnused fails while a gVisor sandbox of this machine runs on the files of a
// template. With Firecracker each has its own disk.
func (d *Dir) CheckUnused(name string) error {
	used, err := d.startedBefore(name, time.Now())
	if err == nil && used {
		err = fmt.Errorf("a sandbox of this machine runs on the files of the template %s", name)
	}
	return err
}

// Remove deletes the files of a template for all runtimes. They go in one step,
// and Open deletes what is left of them when the process ends in the middle.
func (d *Dir) Remove(name string) error {
	if has, err := d.Has(name); err != nil || !has {
		return err
	}
	if err := d.CheckUnused(name); err != nil {
		return err
	}
	dir := filepath.Join(d.path, name)
	if st, err := os.Lstat(dir); err != nil {
		return err
	} else if !st.IsDir() {
		return fmt.Errorf("%s is not a directory (a link?): remove it by hand", dir)
	}
	stage, err := os.MkdirTemp(d.path, stagePrefix)
	if err != nil {
		return err
	}
	return errors.Join(os.Rename(dir, filepath.Join(stage, "gone")), os.RemoveAll(stage))
}

// startedBefore reports whether a gVisor sandbox is there that started from the
// template until a moment. Its OCI bundle, which is written right before it
// starts, says so.
func (d *Dir) startedBefore(name string, until time.Time) (bool, error) {
	bundles, err := filepath.Glob(filepath.Join(d.data, "containers", "*", "bundle", "config.json"))
	if err != nil {
		return false, err
	}
	for _, p := range bundles {
		st, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue // it ended
		}
		if err != nil {
			return false, err
		}
		if st.ModTime().After(until) {
			continue
		}
		b, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var bundle struct {
			Root struct {
				Path string `json:"path"`
			} `json:"root"`
		}
		if err == nil {
			err = json.Unmarshal(b, &bundle)
		}
		if err != nil {
			return false, fmt.Errorf("%s: %w", p, err)
		}
		// The server may know the data directory by another path.
		if strings.HasSuffix(filepath.Clean(bundle.Root.Path), filepath.Join("/templates", name, "rootfs")) {
			return true, nil
		}
	}
	return false, nil
}

func writeFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Chmod(0o644), f.Close()); err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

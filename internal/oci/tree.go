package oci

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Tree is a directory with the files of a system. The links in it count from
// the directory, as they will in the system: none leads out of it.
type Tree struct {
	dir  string
	root *os.Root // a second fence, below the names that resolve gives
	own  bool     // the files get their owners
	dirs map[string]string
}

// NewTree opens the directory of a tree, which nobody else may write in.
func NewTree(dir string) (*Tree, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Tree{dir: dir, root: root, own: os.Geteuid() == 0, dirs: map[string]string{}}, nil
}

func (t *Tree) Close() error { return t.root.Close() }

const maxLinks = 40

// resolve returns where the directory p is, as a name without links ("" is the
// tree itself). What is missing of it is made when create is set.
func (t *Tree) resolve(p string, create bool) (string, error) {
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if at, ok := t.dirs[p]; ok {
		return at, nil
	}
	cur := ""
	todo := strings.Split(p, "/")
	for links := 0; len(todo) > 0; {
		c := todo[0]
		todo = todo[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if cur = path.Dir(cur); cur == "." {
				cur = ""
			}
			continue
		}
		next := path.Join(cur, c)
		fi, err := t.root.Lstat(next)
		switch {
		case errors.Is(err, fs.ErrNotExist) && create:
			if err := t.root.Mkdir(next, 0o755); err != nil {
				return "", err
			}
			cur = next
		case err != nil:
			return "", err
		case fi.Mode()&fs.ModeSymlink != 0:
			if links++; links > maxLinks {
				return "", errorf("the image has a loop of symlinks at %s", p)
			}
			to, err := os.Readlink(filepath.Join(t.dir, next))
			if err != nil {
				return "", err
			}
			if strings.HasPrefix(to, "/") {
				cur = ""
			}
			todo = append(strings.Split(to, "/"), todo...)
		case fi.IsDir():
			cur = next
		default:
			return "", &fs.PathError{Op: "open", Path: p, Err: syscall.ENOTDIR}
		}
	}
	if len(t.dirs) > 4096 {
		clear(t.dirs)
	}
	t.dirs[p] = cur
	return cur, nil
}

// at opens the directory of p, without following a link at the end of p.
func (t *Tree) at(p string, create bool) (dir *os.File, in, name string, err error) {
	p = path.Clean("/" + p)
	if p == "/" {
		return nil, "", "", errors.New("oci: no name")
	}
	in, err = t.resolve(path.Dir(p), create)
	if err != nil {
		return nil, "", "", err
	}
	open := in
	if open == "" {
		open = "."
	}
	dir, err = t.root.Open(open)
	return dir, in, path.Base(p), err
}

// remove deletes name in the directory in, which resolve returned.
func (t *Tree) remove(in, name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return fmt.Errorf("oci: remove %q", name)
	}
	clear(t.dirs)
	return os.RemoveAll(filepath.Join(t.dir, in, name))
}

// WriteFile puts a file in the tree, root's, in place of what is there.
func (t *Tree) WriteFile(p string, r io.Reader, mode fs.FileMode) error {
	h := &tar.Header{Typeflag: tar.TypeReg, Name: p, Mode: int64(mode.Perm()), ModTime: time.Now()}
	_, err := t.add(h, r)
	return err
}

// Mkdir makes a directory of root, and what is missing above it, unless it is
// there.
func (t *Tree) Mkdir(p string, mode fs.FileMode) error {
	if at, err := t.resolve(p, false); err == nil && at != "" {
		return nil
	}
	_, err := t.add(&tar.Header{Typeflag: tar.TypeDir, Name: p, Mode: int64(mode.Perm()) | int64(sticky(mode))}, nil)
	return err
}

func sticky(m fs.FileMode) int {
	if m&fs.ModeSticky != 0 {
		return 0o1000
	}
	return 0
}

// Exists reports whether there is something at p, after its links.
func (t *Tree) Exists(p string) bool {
	for range maxLinks {
		dir, in, name, err := t.at(p, false)
		if err != nil {
			return false
		}
		dir.Close()
		fi, err := t.root.Lstat(path.Join(in, name))
		if err != nil {
			return false
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			return true
		}
		to, err := os.Readlink(filepath.Join(t.dir, in, name))
		if err != nil {
			return false
		}
		if p = to; !strings.HasPrefix(to, "/") {
			p = in + "/" + to
		}
	}
	return false
}

// add makes the file of an entry, in place of what has its name, and returns the
// name it got. Devices, pipes and sockets are left out: "".
func (t *Tree) add(h *tar.Header, r io.Reader) (string, error) {
	dir, in, name, err := t.at(h.Name, true)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	fd := int(dir.Fd())
	full := path.Join(in, name)
	mode := uint32(h.Mode) & 0o7777
	old, err := t.root.Lstat(full)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if exists && !(old.IsDir() && h.Typeflag == tar.TypeDir) {
		if err := t.remove(in, name); err != nil {
			return "", err
		}
		exists = false
	}
	chown := func(flags int) error {
		if !t.own {
			return nil
		}
		return unix.Fchownat(fd, name, h.Uid, h.Gid, flags)
	}
	switch h.Typeflag {
	case tar.TypeDir:
		if !exists {
			if err := unix.Mkdirat(fd, name, 0o700); err != nil {
				return "", err
			}
		}
		if err := chown(unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return "", err
		}
		if !t.own {
			mode |= 0o700 // or nothing could be put in it
		}
		return full, unix.Fchmodat(fd, name, mode, 0)
	case tar.TypeReg, tar.TypeGNUSparse:
		out, err := unix.Openat(fd, name, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err != nil {
			return "", err
		}
		fh := os.NewFile(uintptr(out), full)
		_, err = io.Copy(fh, r)
		if err == nil && t.own {
			err = fh.Chown(h.Uid, h.Gid)
		}
		if err == nil { // after the owner: a change of that drops the setuid bit
			err = unix.Fchmod(out, mode)
		}
		if err = errors.Join(err, fh.Close()); err != nil {
			return "", err
		}
	case tar.TypeSymlink:
		if err := unix.Symlinkat(h.Linkname, fd, name); err != nil {
			return "", err
		}
		clear(t.dirs)
		if err := chown(unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return "", err
		}
	case tar.TypeLink:
		from, _, target, err := t.at(h.Linkname, false)
		if err != nil {
			return "", err
		}
		defer from.Close()
		return full, unix.Linkat(int(from.Fd()), target, fd, name, 0)
	default:
		return "", nil
	}
	if h.ModTime.IsZero() {
		return full, nil
	}
	ts := unix.NsecToTimespec(h.ModTime.UnixNano())
	return full, unix.UtimesNanoAt(fd, name, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}

const (
	whiteout = ".wh."
	opaque   = ".wh..wh..opq"
)

// unpack applies a layer to the tree.
func (s *session) unpack(ctx context.Context, t *Tree, layer string, left *Limits) error {
	fh, err := os.Open(layer)
	if err != nil {
		return err
	}
	defer fh.Close()
	br := bufio.NewReaderSize(fh, 1<<20)
	var r io.Reader = br
	head, _ := br.Peek(4)
	switch {
	case isMagic(head, zstdMagic):
		return errorf("%s has layers compressed with zstd, which this server does not read: use a tag built with gzip", s.ref)
	case isMagic(head, gzipMagic):
		zr, err := gzip.NewReader(br)
		if err != nil {
			return errorf("%s has a broken layer: %v", s.ref, err)
		}
		r = zr
	}
	mine := map[string]bool{} // what this layer made: its whiteouts are for the ones below
	tr := tar.NewReader(&asking{r: r, ask: s.room})
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return s.layerError(err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader || path.Clean("/"+h.Name) == "/" {
			continue
		}
		if left.Files--; left.Files < 0 {
			return errorf("%s has over %d files", s.ref, s.Limits.Files)
		}
		if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeGNUSparse {
			if left.Bytes -= h.Size; left.Bytes < 0 {
				return errorf("%s is over the limit of %d MiB", s.ref, s.Limits.Bytes>>20)
			}
		}
		base := path.Base(path.Clean("/" + h.Name))
		if gone, ok := strings.CutPrefix(base, whiteout); ok {
			if err := t.whiteout(path.Dir(path.Clean("/"+h.Name)), base, gone, mine); err != nil {
				return s.layerError(err)
			}
			continue
		}
		at, err := t.add(h, tr)
		if err != nil {
			return s.layerError(fmt.Errorf("%s: %w", h.Name, err))
		}
		for at != "" && at != "." && !mine[at] {
			mine[at] = true
			at = path.Dir(at)
		}
	}
}

// layerError tells a full disk and the like from a layer that makes no sense.
func (s *session) layerError(err error) error {
	var known *Error
	var pe *fs.PathError
	switch {
	case errors.As(err, &known), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT), errors.Is(err, syscall.EIO), errors.Is(err, fs.ErrPermission):
		return err
	case errors.As(err, &pe):
		err = pe.Err
	}
	return errorf("%s has a layer that can't be unpacked: %v", s.ref, err)
}

func (t *Tree) whiteout(dir, base, name string, mine map[string]bool) error {
	in, err := t.resolve(dir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if base != opaque {
		if name == "" || name == "." || name == ".." {
			return errorf("a whiteout of %q", name)
		}
		if mine[path.Join(in, name)] {
			return nil
		}
		return t.remove(in, name)
	}
	l, err := os.ReadDir(filepath.Join(t.dir, in))
	if err != nil {
		return err
	}
	for _, e := range l {
		if p := path.Join(in, e.Name()); mine[p] {
			// Of a directory in both, only what is new stays.
			if e.IsDir() {
				if err := t.whiteout(p, opaque, "", mine); err != nil {
					return err
				}
			}
			continue
		}
		if err := t.remove(in, e.Name()); err != nil {
			return err
		}
	}
	return nil
}

package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// putTmp is the prefix of a blob being written.
const putTmp = ".put-"

// Disk stores blobs under a directory. Writes are atomic (temp + rename).
type Disk struct {
	Dir string
}

// NewDisk creates the directory if needed.
func NewDisk(dir string) (*Disk, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Disk{Dir: dir}, nil
}

func (d *Disk) path(key string) (string, error) {
	clean := filepath.Clean("/" + key)
	if clean == "/" || strings.Contains(key, "\x00") {
		return "", fmt.Errorf("snapshot: bad key %q", key)
	}
	return filepath.Join(d.Dir, clean), nil
}

// LocalPath implements LocalPather.
func (d *Disk) LocalPath(key string) (string, error) { return d.path(key) }

// Shared implements SharedReporter: a local disk is node-private.
func (d *Disk) Shared() bool { return false }

func (d *Disk) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	p, err := d.path(key)
	if err != nil {
		return 0, err
	}
	return writeAtomic(p, putTmp+"*", r)
}

// Linker is implemented by stores that keep blobs as files on the node's own
// disk and can take a file there without copying it.
type Linker interface {
	LocalPather
	// Link makes key name the file at path: the blob is that file from then
	// on, not a copy. On another file system it fails with an error wrapping
	// syscall.EXDEV. Whoever links a file sees that nothing else writes it.
	Link(key, path string) error
}

var _ Linker = (*Disk)(nil)

// Link implements Linker. The blob is replaced at once, as with Put.
func (d *Disk) Link(key, path string) error {
	dst, err := d.path(key)
	if err != nil {
		return err
	}
	dirMu.Lock()
	defer dirMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(dst), putTmp+"link-"+filepath.Base(dst))
	_ = os.Remove(tmp)
	if err := os.Link(path, tmp); err != nil {
		return err
	}
	err = os.Rename(tmp, dst)
	// A rename between two names of one file does nothing: the key named it
	// already, and only the temporary name has to go.
	if rerr := os.Remove(tmp); err == nil && rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		err = rerr
	}
	return err
}

// dirMu keeps pruneEmptyDirs from removing a directory that a writer has just
// made and not used yet.
var dirMu sync.Mutex

func createTempIn(dir, pattern string) (*os.File, error) {
	dirMu.Lock()
	defer dirMu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(dir, pattern)
}

// writeAtomic writes r to a temporary file beside dst, then renames it. A file
// that was not read yet is cloned, or copied without its holes.
func writeAtomic(dst, tmpPattern string, r io.Reader) (n int64, err error) {
	tmp, err := createTempIn(filepath.Dir(dst), tmpPattern)
	if err != nil {
		return 0, err
	}
	if f, ok := unreadFile(r); ok {
		n, err = CopyFile(tmp, f)
	} else {
		n, err = io.Copy(tmp, r)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}
	return n, nil
}

func unreadFile(r io.Reader) (*os.File, bool) {
	f, ok := r.(*os.File)
	if !ok {
		return nil, false
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, false
	}
	at, err := f.Seek(0, io.SeekCurrent)
	return f, err == nil && at == 0
}

// pruneEmptyDirs removes dir and its parents below root while they are
// empty: a store would otherwise keep a few for every sandbox that ever ran.
func pruneEmptyDirs(dir, root string) {
	dirMu.Lock()
	defer dirMu.Unlock()
	root = filepath.Clean(root)
	for strings.HasPrefix(dir, root+string(filepath.Separator)) && os.Remove(dir) == nil {
		dir = filepath.Dir(dir)
	}
}

func (d *Disk) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}

func (d *Disk) Stat(ctx context.Context, key string) (Info, error) {
	p, err := d.path(key)
	if err != nil {
		return Info{}, err
	}
	st, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, err
	}
	return Info{Key: key, Size: st.Size(), ModTime: st.ModTime()}, nil
}

func (d *Disk) Delete(ctx context.Context, key string) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	pruneEmptyDirs(filepath.Dir(p), d.Dir)
	return nil
}

// List starts at the directory that prefix names, so that the blobs of one
// sandbox cost nothing for those of the others.
func (d *Disk) List(ctx context.Context, prefix string) ([]Info, error) {
	root, err := d.listRoot(prefix)
	if root == "" || err != nil {
		return nil, err
	}
	var out []Info
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // deleted meanwhile
		}
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(d.Dir, p)
		key := filepath.ToSlash(rel)
		if e.IsDir() {
			if p != root && !strings.HasPrefix(key+"/", prefix) {
				return fs.SkipDir // a prefix that ends within a name
			}
			return nil
		}
		if strings.HasPrefix(e.Name(), putTmp) || !strings.HasPrefix(key, prefix) {
			return nil
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		out = append(out, Info{Key: key, Size: info.Size(), ModTime: info.ModTime()})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, err
}

// listRoot is the deepest directory that holds every blob whose key starts with
// prefix, or "" when no key does: one that is not there, one that is not clean
// ("../", "a//b/"), or one that goes through a link, which List does not follow.
func (d *Disk) listRoot(prefix string) (string, error) {
	i := strings.LastIndexByte(prefix, '/')
	if i < 0 {
		return d.Dir, nil
	}
	if clean, err := cleanObjectKey(prefix[:i]); err != nil || clean != prefix[:i] {
		return "", nil
	}
	dir := d.Dir
	for _, name := range strings.Split(prefix[:i], "/") {
		dir = filepath.Join(dir, name)
		st, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !st.IsDir() {
			return "", nil
		}
		if err != nil {
			return "", err
		}
	}
	return dir, nil
}

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

package runtime

import (
	"archive/tar"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// opaqueDir marks a directory of an overlay's upper layer that hides the one
// below, instead of adding to it.
const opaqueDir = "SCHILY.xattr.trusted.overlay.opaque"

// maxTarPasses bounds how often an archive is read for one listing: once, and
// once more for every symlink in the path.
const maxTarPasses = 45

// layer is an archive of files, over the directory below when that is not "".
// Nothing of the archive is kept but what a listing asks about: an image can
// have a million files.
type layer struct {
	open  func() (io.ReadCloser, error)
	names []byte // when not nil, its list (tarlist.go), read instead of it
	below string
	known map[string]*tar.Header // of the names that were looked for; nil = not there
	reads int
}

// tarFiles lists the directory dir of the archive under key.
func tarFiles(ctx context.Context, store snapshot.SnapshotStore, key, below, dir string, limit int) ([]proto.FileEntry, error) {
	if key == "" {
		return nil, errors.New("runtime: the snapshot has no list of files")
	}
	l := &layer{below: below, known: map[string]*tar.Header{}, open: func() (io.ReadCloser, error) {
		if lp, ok := store.(snapshot.LocalPather); ok {
			// A file lets the reader jump over the contents.
			if p, err := lp.LocalPath(key); err == nil {
				if fh, err := os.Open(p); err == nil {
					return fh, nil
				}
			}
		}
		return store.Get(ctx, key)
	}}
	return l.list(ctx, dir, limit)
}

func cleanTarName(name string) string { return strings.TrimPrefix(path.Clean("/"+name), "/") }

// read goes through the archive once and gives each its entries by name.
func (l *layer) read(ctx context.Context, each func(name string, h *tar.Header) error) error {
	if l.reads++; l.reads > maxTarPasses {
		return errors.New("too many symlinks")
	}
	if l.names != nil {
		return readTarList(ctx, l.names, func(h *tar.Header) error { return each(cleanTarName(h.Name), h) })
	}
	rc, err := l.open()
	if err != nil {
		return err
	}
	defer rc.Close()
	for tr := tar.NewReader(rc); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := each(cleanTarName(h.Name), h); err != nil {
			return err
		}
	}
}

// learn looks names up in the archive, all in one go.
func (l *layer) learn(ctx context.Context, names []string) error {
	want := map[string]bool{}
	for _, n := range names {
		if _, ok := l.known[n]; !ok {
			want[n] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	found := map[string]*tar.Header{}
	if err := l.read(ctx, func(name string, h *tar.Header) error {
		if want[name] {
			found[name] = h
		}
		return nil
	}); err != nil {
		return err
	}
	var linked []string
	for n := range want {
		l.known[n] = found[n]
		if h := found[n]; h != nil && h.Typeflag == tar.TypeLink {
			linked = append(linked, cleanTarName(h.Linkname))
		}
	}
	// A hard link is the file it names, which is an earlier entry and no link.
	if len(linked) == 0 {
		return nil
	}
	if err := l.learn(ctx, linked); err != nil {
		return err
	}
	for n := range want {
		if h := found[n]; h != nil && h.Typeflag == tar.TypeLink {
			if to := l.known[cleanTarName(h.Linkname)]; to != nil && to.Typeflag != tar.TypeLink {
				l.known[n] = to
			}
		}
	}
	return nil
}

func isWhiteout(h *tar.Header) bool {
	return h != nil && h.Typeflag == tar.TypeChar && h.Devmajor == 0 && h.Devminor == 0
}

func (l *layer) opaque(name string) bool {
	h := l.known[name]
	return h != nil && h.PAXRecords[opaqueDir] == "y"
}

// parents are the names of all the directories of a path and its own.
func parents(p string) (out []string) {
	for i := range len(p) {
		if p[i] == '/' {
			out = append(out, p[:i])
		}
	}
	return append(out, p)
}

// lowerShows reports whether what is below can be seen at this name, whose
// parents are known.
func (l *layer) lowerShows(name string) bool {
	if l.below == "" || l.opaque("") {
		return false
	}
	all := parents(name)
	for i, p := range all {
		h := l.known[p]
		if h == nil {
			continue
		}
		if i == len(all)-1 {
			return false // it is in the archive
		}
		if h.Typeflag != tar.TypeDir || l.opaque(p) {
			return false
		}
	}
	return true
}

// resolve follows the symlinks of dir, which cannot leave the archive.
func (l *layer) resolve(ctx context.Context, dir string) (string, error) {
	bad := func(err error) error { return &fs.PathError{Op: "open", Path: dir, Err: err} }
	todo := splitName(dir)
	cur := "" // the root
	for links := 0; len(todo) > 0; {
		if todo[0] == ".." {
			cur, todo = path.Dir("/" + cur)[1:], todo[1:]
			continue
		}
		// All that may be needed until the next symlink.
		names, at := []string{""}, cur
		for _, c := range todo {
			if c == ".." {
				break
			}
			at = path.Join(at, c)
			names = append(names, at)
		}
		if err := l.learn(ctx, names); err != nil {
			return "", err
		}
		next := names[1]
		target, isDir := "", false
		if h := l.known[next]; h != nil {
			if isWhiteout(h) {
				return "", bad(fs.ErrNotExist)
			}
			target, isDir = h.Linkname, h.Typeflag == tar.TypeDir
			if h.Typeflag != tar.TypeSymlink {
				target = ""
			}
		} else {
			if !l.lowerShows(next) {
				return "", bad(fs.ErrNotExist)
			}
			// No parent of it is a symlink: those were followed.
			p := filepath.Join(l.below, next)
			fi, err := os.Lstat(p)
			if err != nil {
				return "", bad(errors.Unwrap(err))
			}
			if isDir = fi.IsDir(); fi.Mode()&fs.ModeSymlink != 0 {
				if target, err = os.Readlink(p); err != nil {
					return "", bad(errors.Unwrap(err))
				}
			}
		}
		todo = todo[1:]
		switch {
		case target != "":
			if links++; links > 40 {
				return "", bad(errors.New("too many symlinks"))
			}
			if strings.HasPrefix(target, "/") {
				cur = ""
			}
			todo = append(splitName(target), todo...)
		case isDir:
			cur = next
		default:
			return "", bad(ErrNotDir)
		}
	}
	return cur, nil
}

func splitName(p string) (out []string) {
	for _, c := range strings.Split(p, "/") {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}

func (l *layer) list(ctx context.Context, dir string, limit int) ([]proto.FileEntry, error) {
	at, err := l.resolve(ctx, dir)
	if err != nil {
		return nil, err
	}
	if err := l.learn(ctx, append(parents(at), "")); err != nil {
		return nil, err
	}
	shown := path.Clean("/" + dir)
	in := map[string]*tar.Header{} // nil: only as the directory of something else
	if err := l.read(ctx, func(name string, h *tar.Header) error {
		if at != "" {
			rest, ok := strings.CutPrefix(name, at+"/")
			if !ok {
				return nil
			}
			name = rest
		}
		if name == "" {
			return nil
		}
		name, _, nested := strings.Cut(name, "/")
		if !nested {
			in[name] = h
		} else if _, ok := in[name]; !ok {
			in[name] = nil
		}
		if len(in) > 2*limit { // some may be whiteouts
			return ErrTooManyFiles
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var linked []string
	for _, h := range in {
		if h != nil && h.Typeflag == tar.TypeLink {
			linked = append(linked, cleanTarName(h.Linkname))
		}
	}
	if err := l.learn(ctx, linked); err != nil {
		return nil, err
	}
	out := []proto.FileEntry{}
	for name, h := range in {
		e := proto.FileEntry{Name: name, Path: path.Join(shown, name)}
		if h != nil && h.Typeflag == tar.TypeLink {
			if to := l.known[cleanTarName(h.Linkname)]; to != nil {
				h = to
			}
		}
		switch {
		case isWhiteout(h):
			continue
		case h == nil:
			e.Mode, e.IsDir = (fs.ModeDir | 0o755).String(), true
		default:
			fi := h.FileInfo()
			e.Size, e.Mode, e.IsDir, e.ModTime = fi.Size(), fi.Mode().String(), fi.IsDir(), fi.ModTime().UTC()
		}
		out = append(out, e)
	}
	if l.below != "" && l.lowerShowsDir(at) {
		if err := l.addBelow(at, shown, in, limit, &out); err != nil {
			return nil, err
		}
	}
	if len(out) > limit {
		return nil, ErrTooManyFiles
	}
	slices.SortFunc(out, func(a, b proto.FileEntry) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// lowerShowsDir is lowerShows for a directory, which may be in both.
func (l *layer) lowerShowsDir(name string) bool {
	for _, p := range parents(name) {
		if h := l.known[p]; h != nil && (h.Typeflag != tar.TypeDir || l.opaque(p)) {
			return false
		}
	}
	return !l.opaque("")
}

func (l *layer) addBelow(at, shown string, in map[string]*tar.Header, limit int, out *[]proto.FileEntry) error {
	d, err := os.Open(filepath.Join(l.below, at))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // only above
	}
	if err != nil {
		return err
	}
	defer d.Close()
	if fi, err := d.Stat(); err != nil || !fi.IsDir() {
		return err
	}
	for {
		l, err := d.ReadDir(1000)
		for _, f := range l {
			if h, ok := in[f.Name()]; ok && h != nil {
				continue
			}
			fi, err := f.Info()
			if err != nil {
				return err
			}
			if _, ok := in[f.Name()]; ok { // what is in it is above
				*out = slices.DeleteFunc(*out, func(e proto.FileEntry) bool { return e.Name == f.Name() })
			}
			*out = append(*out, proto.FileEntry{Name: f.Name(), Path: path.Join(shown, f.Name()), Size: fi.Size(),
				Mode: fi.Mode().String(), IsDir: fi.IsDir(), ModTime: fi.ModTime().UTC()})
			if len(*out) > limit {
				return ErrTooManyFiles
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("runtime: list %s: %w", at, err)
		}
	}
}

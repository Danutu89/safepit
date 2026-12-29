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
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// Usage is what the files of an archive take.
type Usage struct {
	Bytes int64 // in blocks of 4 KiB, as on a disk
	Files int64
}

// Unpack puts the files of a tar of a whole system, compressed with gzip or
// not, in the tree. Its links count from the tree, as those of a layer do, but
// a name that leads out is an error here, and nothing in it is a whiteout.
// Devices, pipes and sockets are left out. room is asked now and then whether
// to go on.
func (t *Tree) Unpack(ctx context.Context, archive io.Reader, limits Limits, room func() error) (Usage, error) {
	var used Usage
	ask := func() error { return errors.Join(ctx.Err(), room()) }
	br := bufio.NewReaderSize(archive, 1<<20)
	var r io.Reader = br
	if head, _ := br.Peek(4); isMagic(head, gzipMagic) {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return used, fmt.Errorf("the archive is broken: %w", err)
		}
		r = zr
	} else if isMagic(head, zstdMagic) {
		return used, errorf("the archive is compressed with zstd: use gzip, or none")
	}
	tr := tar.NewReader(&asking{r: r, ask: ask})
	for {
		h, err := tr.Next()
		if err == io.EOF {
			if used.Files == 0 {
				return used, errorf("the archive has no files")
			}
			return used, nil
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return used, fmt.Errorf("the archive can't be read: %w", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if leadsOut(h.Name) || h.Typeflag == tar.TypeLink && leadsOut(h.Linkname) {
			return used, errorf("the archive has a name that leads out of it: %q", h.Name)
		}
		if path.Clean(h.Name) == "." {
			continue
		}
		if used.Files++; used.Files > limits.Files {
			return used, errorf("the archive has over %d files", limits.Files)
		}
		if h.Size < 0 || h.Size > limits.Bytes {
			return used, tooLarge(limits)
		}
		if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeGNUSparse {
			used.Bytes += (h.Size + 4095) &^ 4095
		} else {
			used.Bytes += 4096
		}
		if used.Bytes > limits.Bytes {
			return used, tooLarge(limits)
		}
		if _, err := t.add(h, tr); err != nil {
			return used, fmt.Errorf("unpack %q: %w", h.Name, err)
		}
	}
}

func tooLarge(l Limits) error { return errorf("the archive has over %d MiB of files", l.Bytes>>20) }

// leadsOut reports whether a name in an archive could mean a place outside it.
func leadsOut(name string) bool {
	return name == "" || strings.HasPrefix(name, "/") || slices.Contains(strings.Split(name, "/"), "..")
}

// Open opens the regular file at p, after its links, which count from the tree.
func (t *Tree) Open(p string) (*os.File, error) {
	for range maxLinks {
		dir, in, name, err := t.at(p, false)
		if err != nil {
			return nil, err
		}
		dir.Close()
		full := path.Join(in, name)
		fi, err := t.root.Lstat(full)
		if err != nil {
			return nil, err
		}
		if fi.Mode().IsRegular() {
			return t.root.OpenFile(full, os.O_RDONLY|unix.O_NOFOLLOW, 0)
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			return nil, fmt.Errorf("%s is not a file", p)
		}
		to, err := os.Readlink(filepath.Join(t.dir, full))
		if err != nil {
			return nil, err
		}
		if p = to; !strings.HasPrefix(to, "/") {
			p = in + "/" + to
		}
	}
	return nil, fmt.Errorf("%s is a loop of symlinks", p)
}

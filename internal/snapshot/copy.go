package snapshot

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

const (
	copyBuffer = 1 << 20
	copyPage   = 4 << 10
	copyPiece  = 8 << 20 // between two waits of CopyInPieces
)

var zeroPage [copyPage]byte

// CopyFile makes dst, a new empty file, hold what src holds from its start:
// with a reflink where the file system has them, else by copying only what is
// not zero. Disk images and guest memory are mostly holes and zero pages, which
// stay holes in dst.
func CopyFile(dst, src *os.File) (int64, error) {
	st, err := src.Stat()
	if err != nil {
		return 0, err
	}
	if reflink(dst, src) == nil {
		return st.Size(), nil
	}
	return st.Size(), copySparse(dst, src, st.Size(), nil)
}

// CopyInPieces is CopyFile without the reflink, for work in the background:
// after every few megabytes written it calls wait, whose error ends the copy.
func CopyInPieces(dst, src *os.File, wait func() error) error {
	st, err := src.Stat()
	if err != nil {
		return err
	}
	return copySparse(dst, src, st.Size(), wait)
}

// HasReflinks reports whether CopyFile shares the data of files in dir instead
// of copying it.
func HasReflinks(dir string) bool {
	src, err := os.CreateTemp(dir, ".reflink-*")
	if err != nil {
		return false
	}
	defer os.Remove(src.Name())
	defer src.Close()
	dst, err := os.CreateTemp(dir, ".reflink-*")
	if err != nil {
		return false
	}
	defer os.Remove(dst.Name())
	defer dst.Close()
	_, err = src.Write(zeroPage[:])
	return err == nil && reflink(dst, src) == nil
}

func copySparse(dst, src *os.File, size int64, wait func() error) error {
	// The size first: what is not written below is a hole.
	if err := dst.Truncate(size); err != nil {
		return err
	}
	buf := make([]byte, min(copyBuffer, max(size, 1)))
	piece := 0
	for off := int64(0); off < size; {
		start, end := nextData(src, off, size)
		for off = start; off < end; {
			n, err := src.ReadAt(buf[:min(int64(len(buf)), end-off)], off)
			if werr := writeNonZero(dst, buf[:n], off); werr != nil {
				return werr
			}
			off += int64(n)
			if piece += n; wait != nil && piece >= copyPiece {
				piece = 0
				if err := wait(); err != nil {
					return err
				}
			}
			if errors.Is(err, io.EOF) && off < size {
				return io.ErrUnexpectedEOF // cut meanwhile
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
		}
	}
	return nil
}

// CopyChanged is CopyFile for a dst that already holds the same as base, of the
// size of src: it writes only the pages of src that differ from base.
func CopyChanged(dst, src, base *os.File) error {
	st, err := src.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	buf, was := make([]byte, min(copyBuffer, max(size, 1))), make([]byte, min(copyBuffer, max(size, 1)))
	for off := int64(0); off < size; {
		start, _ := nextData(src, off, size)
		baseStart, _ := nextData(base, off, size)
		if off = min(start, baseStart); off == size {
			break
		}
		n := int(min(int64(len(buf)), size-off))
		for _, r := range []struct {
			f *os.File
			p []byte
		}{{src, buf[:n]}, {base, was[:n]}} {
			if got, err := r.f.ReadAt(r.p, off); got < n {
				return cmp.Or(err, io.ErrUnexpectedEOF)
			}
		}
		for from := 0; from < n; {
			to := from
			for to < n && !bytes.Equal(buf[to:min(to+copyPage, n)], was[to:min(to+copyPage, n)]) {
				to = min(to+copyPage, n)
			}
			if to > from {
				if _, err := dst.WriteAt(buf[from:to], off+int64(from)); err != nil {
					return err
				}
			}
			from = to + copyPage // past the equal page that ended the run
		}
		off += int64(n)
	}
	return nil
}

// writeNonZero writes the pages of p that hold something, neighbours together.
func writeNonZero(dst *os.File, p []byte, off int64) error {
	for from := 0; from < len(p); {
		to := from
		for to < len(p) && !isZero(p[to:min(to+copyPage, len(p))]) {
			to = min(to+copyPage, len(p))
		}
		if to > from {
			if _, err := dst.WriteAt(p[from:to], off+int64(from)); err != nil {
				return err
			}
		}
		from = to + copyPage // past the zero page that ended the run
	}
	return nil
}

func isZero(p []byte) bool { return bytes.Equal(p, zeroPage[:len(p)]) }

// nextData finds the first stretch of data in f at or after off, below size.
// Both ends are size when only a hole is left, and a file system that can't
// tell has nothing but data.
func nextData(f *os.File, off, size int64) (start, end int64) {
	start, err := unix.Seek(int(f.Fd()), off, unix.SEEK_DATA)
	if errors.Is(err, unix.ENXIO) {
		return size, size
	}
	if err != nil {
		return off, size
	}
	if end, err = unix.Seek(int(f.Fd()), start, unix.SEEK_HOLE); err != nil || end > size {
		end = size
	}
	return min(start, size), end
}

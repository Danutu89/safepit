// Package ext4 reads files out of an ext4 image without mounting it: a node
// lists what is in the disk of a snapshot, whose contents nobody vouches for.
// It never writes. Changes that are still in the journal are applied in memory.
package ext4

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"
)

var le = binary.LittleEndian

const (
	superOffset = 1024
	superMagic  = 0xEF53
	rootInode   = 2

	incompatRecover  = 0x4
	incompatMetaBG   = 0x10
	incompatExtents  = 0x40
	incompat64bit    = 0x80
	incompatFlexBG   = 0x200
	incompatCsumSeed = 0x2000
	incompatFiletype = 0x2
	incompatLargeDir = 0x4000
	// Anything else changes the format in a way this reader does not know.
	incompatKnown = incompatFiletype | incompatRecover | incompatMetaBG | incompatExtents | incompat64bit | incompatFlexBG | incompatCsumSeed | incompatLargeDir

	flagExtents = 0x80000
	flagInline  = 0x10000000

	maxLinks    = 40      // symlinks followed in one path
	maxDirBytes = 1 << 28 // of one directory
	maxDepth    = 5       // of an extent tree, as in the kernel
)

// ErrTooMany is returned for a directory with more entries than asked for.
var ErrTooMany = errors.New("ext4: the directory has too many entries")

// ErrNotDir is a path that goes through, or ends at, what is no directory.
var ErrNotDir = errors.New("not a directory")

// FS is an open image.
type FS struct {
	r         io.ReaderAt
	size      int64
	block     int64
	blocks    int64
	inodes    uint32
	perGroup  uint32
	inodeSize int64
	descSize  int64
	firstData int64
	metaBG    uint32
	hasMetaBG bool
	blocksPer int64
	journal   map[int64]int64 // block -> the block of the journal that replaces it
	escaped   map[int64]bool  // blocks of the journal that lost their first bytes
}

// Open reads the superblock and the journal of an image of this size.
func Open(r io.ReaderAt, size int64) (*FS, error) {
	sb := make([]byte, 1024)
	if err := readAt(r, sb, superOffset); err != nil {
		return nil, fmt.Errorf("ext4: superblock: %w", err)
	}
	if le.Uint16(sb[0x38:]) != superMagic {
		return nil, errors.New("ext4: not an ext4 image")
	}
	logBlock := le.Uint32(sb[0x18:])
	if logBlock > 6 {
		return nil, fmt.Errorf("ext4: block size 2^%d KiB", logBlock)
	}
	f := &FS{
		r: r, size: size, block: 1024 << logBlock,
		blocks: int64(le.Uint32(sb[0x4:])), inodes: le.Uint32(sb[0x0:]), perGroup: le.Uint32(sb[0x28:]),
		firstData: int64(le.Uint32(sb[0x14:])), blocksPer: int64(le.Uint32(sb[0x20:])),
		inodeSize: 128, descSize: 32, metaBG: le.Uint32(sb[0x104:]),
	}
	incompat := le.Uint32(sb[0x60:])
	if le.Uint32(sb[0x4c:]) == 0 { // revision 0
		incompat = 0
	} else {
		f.inodeSize = int64(le.Uint16(sb[0x58:]))
	}
	if extra := incompat &^ incompatKnown; extra != 0 {
		return nil, fmt.Errorf("ext4: unsupported features %#x", extra)
	}
	if incompat&incompat64bit != 0 {
		f.blocks |= int64(le.Uint32(sb[0x150:])) << 32
		f.descSize = int64(le.Uint16(sb[0xfe:]))
	}
	f.hasMetaBG = incompat&incompatMetaBG != 0
	switch {
	case f.inodeSize < 128 || f.inodeSize > f.block || f.inodeSize&(f.inodeSize-1) != 0,
		f.descSize < 32 || f.descSize > 1024 || f.descSize&(f.descSize-1) != 0,
		f.perGroup == 0, f.blocksPer == 0, f.inodes < rootInode, f.blocks <= 0, f.blocks > 1<<48:
		return nil, errors.New("ext4: a superblock that makes no sense")
	}
	if incompat&incompatRecover != 0 {
		if err := f.readJournal(le.Uint32(sb[0xe0:])); err != nil {
			return nil, err
		}
	}
	return f, nil
}

func readAt(r io.ReaderAt, p []byte, off int64) error {
	n, err := r.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if err == nil || err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return err
}

// readBlock returns a whole block, from the journal when it has a newer one.
func (f *FS) readBlock(n int64) ([]byte, error) {
	if n < 0 || n >= f.blocks {
		return nil, fmt.Errorf("ext4: block %d is outside the file system", n)
	}
	if j, ok := f.journal[n]; ok {
		n = j
	}
	b := make([]byte, f.block)
	if err := readAt(f.r, b, n*f.block); err != nil {
		return nil, fmt.Errorf("ext4: block %d: %w", n, err)
	}
	if f.escaped[n] {
		be.PutUint32(b, jbdMagic) // the journal does not keep its own magic in others
	}
	return b, nil
}

type inode struct {
	num   uint32
	mode  uint16
	uid   uint32
	gid   uint32
	size  int64
	flags uint32
	mtime time.Time
	data  [60]byte // the block map, the extent tree or a short symlink
}

const (
	typeMask = 0xF000
	typeFifo = 0x1000
	typeChar = 0x2000
	typeDir  = 0x4000
	typeBlk  = 0x6000
	typeReg  = 0x8000
	typeLink = 0xA000
	typeSock = 0xC000
)

func (i *inode) isDir() bool { return i.mode&typeMask == typeDir }

func (i *inode) fileMode() fs.FileMode {
	m := fs.FileMode(i.mode & 0o777)
	switch i.mode & typeMask {
	case typeFifo:
		m |= fs.ModeNamedPipe
	case typeChar:
		m |= fs.ModeDevice | fs.ModeCharDevice
	case typeDir:
		m |= fs.ModeDir
	case typeBlk:
		m |= fs.ModeDevice
	case typeLink:
		m |= fs.ModeSymlink
	case typeSock:
		m |= fs.ModeSocket
	}
	for bit, mode := range map[uint16]fs.FileMode{0o4000: fs.ModeSetuid, 0o2000: fs.ModeSetgid, 0o1000: fs.ModeSticky} {
		if i.mode&bit != 0 {
			m |= mode
		}
	}
	return m
}

func (f *FS) descriptorBlock(group int64) (block, offset int64) {
	perBlock := f.block / f.descSize
	idx := group / perBlock
	if !f.hasMetaBG || idx < int64(f.metaBG) {
		return f.firstData + 1 + idx, group % perBlock * f.descSize
	}
	// With meta_bg the descriptors are in the first group of those they
	// describe, after its backup superblock if it has one.
	first := idx * perBlock
	block = f.firstData + first*f.blocksPer
	if hasSuper(first) {
		block++
	}
	return block, group % perBlock * f.descSize
}

func hasSuper(group int64) bool {
	if group <= 1 {
		return true
	}
	for _, p := range []int64{3, 5, 7} {
		n := p
		for n < group {
			n *= p
		}
		if n == group {
			return true
		}
	}
	return false
}

func (f *FS) inode(n uint32) (*inode, error) {
	if n == 0 || n > f.inodes {
		return nil, fmt.Errorf("ext4: inode %d is outside the file system", n)
	}
	group, idx := int64((n-1)/f.perGroup), int64((n-1)%f.perGroup)
	at, off := f.descriptorBlock(group)
	desc, err := f.readBlock(at)
	if err != nil {
		return nil, err
	}
	table := int64(le.Uint32(desc[off+0x8:]))
	if f.descSize >= 64 {
		table |= int64(le.Uint32(desc[off+0x28:])) << 32
	}
	b, err := f.readBlock(table + idx*f.inodeSize/f.block)
	if err != nil {
		return nil, err
	}
	b = b[idx*f.inodeSize%f.block:][:f.inodeSize]
	i := &inode{
		num: n, mode: le.Uint16(b), uid: uint32(le.Uint16(b[0x2:])) | uint32(le.Uint16(b[0x78:]))<<16,
		gid:  uint32(le.Uint16(b[0x18:])) | uint32(le.Uint16(b[0x7a:]))<<16,
		size: int64(le.Uint32(b[0x4:])) | int64(le.Uint32(b[0x6c:]))<<32, flags: le.Uint32(b[0x20:]),
		mtime: time.Unix(int64(int32(le.Uint32(b[0x10:]))), 0).UTC(),
	}
	copy(i.data[:], b[0x28:])
	if f.inodeSize > 0x8c && le.Uint16(b[0x80:]) >= 0x8c-0x80 {
		extra := le.Uint32(b[0x88:]) // two bits of seconds, 30 of nanoseconds
		i.mtime = time.Unix(i.mtime.Unix()+int64(extra&3)<<32, int64(extra>>2)).UTC()
	}
	if i.size < 0 {
		return nil, fmt.Errorf("ext4: inode %d has size %d", n, i.size)
	}
	if i.flags&flagInline != 0 {
		return nil, fmt.Errorf("ext4: inode %d keeps its data inline", n)
	}
	return i, nil
}

// blockOf returns where block n of a file is; 0 is a hole.
func (f *FS) blockOf(i *inode, n int64) (int64, error) {
	if i.flags&flagExtents != 0 {
		return f.extent(i, n)
	}
	per := f.block / 4
	if n < 12 {
		return int64(le.Uint32(i.data[n*4:])), nil
	}
	n -= 12
	span := per
	for level := 1; level <= 3; level++ {
		if n < span {
			at := int64(le.Uint32(i.data[(11+level)*4:]))
			for span /= per; ; span /= per {
				if at == 0 {
					return 0, nil
				}
				b, err := f.readBlock(at)
				if err != nil {
					return 0, err
				}
				at = int64(le.Uint32(b[n/span*4:]))
				n %= span
				if span == 1 {
					return at, nil
				}
			}
		}
		n -= span
		span *= per
	}
	return 0, fmt.Errorf("ext4: inode %d: block %d is too far", i.num, n)
}

func (f *FS) extent(i *inode, n int64) (int64, error) {
	bad := fmt.Errorf("ext4: inode %d has a broken extent tree", i.num)
	node := i.data[:]
	for depth := -1; ; {
		if le.Uint16(node) != 0xF30A {
			return 0, bad
		}
		entries, d := int(le.Uint16(node[2:])), int(le.Uint16(node[6:]))
		if entries > len(node)/12-1 || d > maxDepth || depth >= 0 && d != depth-1 {
			return 0, bad
		}
		depth = d
		if depth == 0 {
			for e := range entries {
				x := node[12+e*12:]
				first, count := int64(le.Uint32(x)), int64(le.Uint16(x[4:]))
				written := count <= 32768
				if !written {
					count -= 32768
				}
				if n < first || n >= first+count {
					continue
				}
				if !written {
					return 0, nil // preallocated, reads as zeros
				}
				return (int64(le.Uint16(x[6:]))<<32 | int64(le.Uint32(x[8:]))) + n - first, nil
			}
			return 0, nil
		}
		next := int64(-1)
		for e := range entries {
			x := node[12+e*12:]
			if int64(le.Uint32(x)) > n {
				break
			}
			next = int64(le.Uint16(x[8:]))<<32 | int64(le.Uint32(x[4:]))
		}
		if next < 0 {
			return 0, nil
		}
		b, err := f.readBlock(next)
		if err != nil {
			return 0, err
		}
		node = b
	}
}

// readInode reads at off of a file, up to its end.
func (f *FS) readInode(i *inode, p []byte, off int64) (int, error) {
	if off >= i.size {
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), i.size-off)]
	for done := 0; done < len(p); {
		at := off + int64(done)
		n, err := f.blockOf(i, at/f.block)
		if err != nil {
			return done, err
		}
		in := at % f.block
		part := p[done:min(len(p), done+int(f.block-in))]
		if n == 0 {
			clear(part)
		} else {
			b, err := f.readBlock(n)
			if err != nil {
				return done, err
			}
			copy(part, b[in:])
		}
		done += len(part)
	}
	return len(p), nil
}

type dirent struct {
	name  string
	inode uint32
}

func (f *FS) readDir(i *inode, each func(dirent) error) error {
	if i.size > maxDirBytes {
		return fmt.Errorf("ext4: inode %d: a directory of %d bytes", i.num, i.size)
	}
	b := make([]byte, f.block)
	for off := int64(0); off < i.size; off += f.block {
		n, err := f.readInode(i, b, off)
		if err != nil {
			return err
		}
		// The blocks of a hash index look like one unused entry.
		for p := b[:n]; len(p) >= 8; {
			size := int(le.Uint16(p[4:]))
			if f.block == 65536 && (size == 65535 || size == 0) {
				size = 65536
			}
			nameLen := int(p[6])
			if size < 8 || size > len(p) || 8+nameLen > size {
				return fmt.Errorf("ext4: inode %d has a broken directory", i.num)
			}
			if num := le.Uint32(p); num != 0 {
				if err := each(dirent{string(p[8 : 8+nameLen]), num}); err != nil {
					return err
				}
			}
			p = p[size:]
		}
	}
	return nil
}

var errFound = errors.New("found")

func (f *FS) lookup(dir *inode, name string) (uint32, error) {
	var num uint32
	err := f.readDir(dir, func(d dirent) error {
		if d.name == name {
			num = d.inode
			return errFound
		}
		return nil
	})
	if err == errFound {
		return num, nil
	}
	if err == nil {
		err = fs.ErrNotExist
	}
	return 0, err
}

func (f *FS) target(i *inode) (string, error) {
	if i.size > 4096 {
		return "", fmt.Errorf("ext4: inode %d: a symlink of %d bytes", i.num, i.size)
	}
	if i.size < int64(len(i.data)) && i.flags&flagExtents == 0 {
		return string(i.data[:i.size]), nil
	}
	b := make([]byte, i.size)
	if _, err := f.readInode(i, b, 0); err != nil && err != io.EOF {
		return "", err
	}
	return string(b), nil
}

// resolve finds the inode of a path from the root, through the symlinks of the
// image, which cannot lead out of it.
func (f *FS) resolve(name string) (*inode, string, error) {
	todo := splitPath(name)
	root, err := f.inode(rootInode)
	if err != nil {
		return nil, "", err
	}
	stack := []*inode{root}
	names := []string{}
	for links := 0; len(todo) > 0; {
		c := todo[0]
		todo = todo[1:]
		cur := stack[len(stack)-1]
		if !cur.isDir() {
			return nil, "", &fs.PathError{Op: "open", Path: name, Err: ErrNotDir}
		}
		if c == ".." {
			if len(stack) > 1 {
				stack, names = stack[:len(stack)-1], names[:len(names)-1]
			}
			continue
		}
		num, err := f.lookup(cur, c)
		if err != nil {
			return nil, "", &fs.PathError{Op: "open", Path: name, Err: err}
		}
		next, err := f.inode(num)
		if err != nil {
			return nil, "", err
		}
		if next.mode&typeMask != typeLink {
			stack, names = append(stack, next), append(names, c)
			continue
		}
		if links++; links > maxLinks {
			return nil, "", &fs.PathError{Op: "open", Path: name, Err: errors.New("too many symlinks")}
		}
		to, err := f.target(next)
		if err != nil {
			return nil, "", err
		}
		if strings.HasPrefix(to, "/") {
			stack, names = stack[:1], names[:0]
		}
		todo = append(splitPath(to), todo...)
	}
	return stack[len(stack)-1], "/" + strings.Join(names, "/"), nil
}

func splitPath(p string) (out []string) {
	for _, c := range strings.Split(p, "/") {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}

// Info is a file of the image.
type Info struct {
	Name    string
	Path    string
	Size    int64
	Mode    fs.FileMode
	ModTime time.Time
}

func (i *inode) info(p string) Info {
	return Info{Name: path.Base(p), Path: p, Size: i.size, Mode: i.fileMode(), ModTime: i.mtime}
}

// ReadDir lists a directory, in the order of the disk. A symlink in it is
// itself, not what it points to. ErrTooMany: it has over limit entries.
func (f *FS) ReadDir(name string, limit int) ([]Info, error) {
	dir, _, err := f.resolve(name)
	if err != nil {
		return nil, err
	}
	if !dir.isDir() {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: ErrNotDir}
	}
	base := path.Clean("/" + name)
	var l []dirent
	err = f.readDir(dir, func(d dirent) error {
		if d.name == "." || d.name == ".." {
			return nil
		}
		if strings.ContainsAny(d.name, "/\x00") || d.name == "" {
			return fmt.Errorf("ext4: inode %d has a broken directory", dir.num)
		}
		if len(l) == limit {
			return ErrTooMany
		}
		l = append(l, d)
		return nil
	})
	// A hash index leaves the names in no order of their inodes. Those are read
	// in theirs: each block of a table once, however far the disk is.
	out := make([]Info, len(l))
	read := func(at int) error {
		i, err := f.inode(l[at].inode)
		if err == nil {
			out[at] = i.info(path.Join(base, l[at].name))
		}
		return err
	}
	order := make([]int, len(l))
	for at := range order {
		order[at] = at
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(l[a].inode, l[b].inode) })
	for _, at := range order {
		if bad := read(at); bad != nil {
			// The error is that of the first bad name in the directory.
			for n := range at {
				if out[n].Path == "" {
					if err := read(n); err != nil {
						return out[:n], err
					}
				}
			}
			return out[:at], bad
		}
	}
	return out, err
}

// Stat describes the file at a path, after the symlinks of the path.
func (f *FS) Stat(name string) (Info, error) {
	i, _, err := f.resolve(name)
	if err != nil {
		return Info{}, err
	}
	return i.info(path.Clean("/" + name)), nil
}

// Open returns the contents of a regular file.
func (f *FS) Open(name string) (*io.SectionReader, error) {
	i, _, err := f.resolve(name)
	if err != nil {
		return nil, err
	}
	if i.mode&typeMask != typeReg {
		return nil, &fs.PathError{Op: "open", Path: name, Err: errors.New("not a regular file")}
	}
	return io.NewSectionReader(&file{f, i}, 0, i.size), nil
}

type file struct {
	fs *FS
	i  *inode
}

func (r *file) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.fs.readInode(r.i, p, off)
	if err == nil && n < len(p) {
		err = io.EOF
	}
	return n, err
}

package ext4

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"
)

// made is a small image written by hand, for what mkfs and a kernel don't put in
// one on demand: 64 blocks of 1 KiB, 16 inodes, block maps.
//
//	1 superblock, 2 descriptors, 3-4 inodes, 5 the root directory, 6 "f",
//	10-29 for the tests, 30-41 the journal
type made []byte

const (
	madeBlock  = 1024
	journalIno = 8
	fileIno    = 11
	journalAt  = 30
	journalLen = 12
)

func newMade() made {
	m := made(make([]byte, 64*madeBlock))
	sb := m.block(1)
	le.PutUint32(sb[0x0:], 16) // inodes
	le.PutUint32(sb[0x4:], 64) // blocks
	le.PutUint32(sb[0x14:], 1) // the first block
	le.PutUint32(sb[0x20:], 8192)
	le.PutUint32(sb[0x28:], 16) // inodes per group
	le.PutUint16(sb[0x38:], superMagic)
	le.PutUint32(sb[0x4c:], 1) // revision
	le.PutUint16(sb[0x58:], 128)
	le.PutUint32(sb[0x60:], incompatFiletype)
	le.PutUint32(sb[0xe0:], journalIno)
	le.PutUint32(m.block(2)[0x8:], 3)
	m.inode(rootInode, typeDir|0o755, madeBlock, 5)
	m.dir(5, "f", fileIno)
	m.inode(fileIno, typeReg|0o644, 3, 6)
	copy(m.block(6), "old")
	return m
}

func (m made) block(n int) []byte { return m[n*madeBlock:][:madeBlock] }

// inode writes one, with its first blocks.
func (m made) inode(n int, mode uint16, size uint32, blocks ...uint32) []byte {
	b := m[3*madeBlock+(n-1)*128:][:128]
	clear(b)
	le.PutUint16(b, mode)
	le.PutUint32(b[0x4:], size)
	for i, at := range blocks {
		le.PutUint32(b[0x28+4*i:], at)
	}
	return b
}

// dir writes a directory with one name, whose entry fills the block.
func (m made) dir(at int, name string, inode uint32) []byte {
	b := m.block(at)
	clear(b)
	le.PutUint32(b, inode)
	le.PutUint16(b[4:], madeBlock)
	b[6] = byte(len(name))
	copy(b[8:], name)
	return b
}

func (m made) open() (*FS, error) { return Open(bytes.NewReader(m), int64(len(m))) }

func (m made) read(t *testing.T, name string) (string, error) {
	t.Helper()
	f, err := m.open()
	if err != nil {
		return "", err
	}
	r, err := f.Open(name)
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(r)
	return string(b), err
}

func TestSuperblockRefused(t *testing.T) {
	if got, err := newMade().read(t, "f"); err != nil || got != "old" {
		t.Fatalf("the image itself is wrong: %q, %v", got, err)
	}
	for name, tc := range map[string]struct {
		change func(sb []byte)
		want   string
	}{
		"huge blocks":         {func(sb []byte) { le.PutUint32(sb[0x18:], 7) }, "block size 2^7"},
		"an unknown feature":  {func(sb []byte) { le.PutUint32(sb[0x60:], incompatFiletype|0x10000) }, "unsupported features 0x10000"},
		"tiny inodes":         {func(sb []byte) { le.PutUint16(sb[0x58:], 64) }, "makes no sense"},
		"inodes over a block": {func(sb []byte) { le.PutUint16(sb[0x58:], 2048) }, "makes no sense"},
		"uneven inodes":       {func(sb []byte) { le.PutUint16(sb[0x58:], 130) }, "makes no sense"},
		"no inodes a group":   {func(sb []byte) { le.PutUint32(sb[0x28:], 0) }, "makes no sense"},
		"no blocks":           {func(sb []byte) { le.PutUint32(sb[0x4:], 0) }, "makes no sense"},
		"no blocks a group":   {func(sb []byte) { le.PutUint32(sb[0x20:], 0) }, "makes no sense"},
		"no root":             {func(sb []byte) { le.PutUint32(sb[0x0:], 1) }, "makes no sense"},
		"no descriptors":      {func(sb []byte) { le.PutUint32(sb[0x60:], incompat64bit) }, "makes no sense"},
	} {
		m := newMade()
		tc.change(m.block(1))
		if _, err := m.open(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	// Revision 0 has inodes of 128 bytes and no features, whatever is there.
	m := newMade()
	le.PutUint32(m.block(1)[0x4c:], 0)
	le.PutUint16(m.block(1)[0x58:], 0)
	le.PutUint32(m.block(1)[0x60:], 0xffffffff)
	if got, err := m.read(t, "f"); err != nil || got != "old" {
		t.Errorf("revision 0: %q, %v", got, err)
	}
}

// A guest can write anything on its disk: every lie is an error, and none reads
// outside of the image.
func TestBrokenFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(m made)
		want   string
	}{
		"a block outside":       {func(m made) { m.inode(fileIno, typeReg, 3, 64) }, "block 64 is outside"},
		"an inode outside":      {func(m made) { m.dir(5, "f", 17) }, "inode 17 is outside"},
		"a root elsewhere":      {func(m made) { le.PutUint32(m.block(2)[0x8:], 1000) }, "is outside"},
		"descriptors elsewhere": {func(m made) { le.PutUint32(m.block(1)[0x14:], 100) }, "is outside"},
		"a negative size":       {func(m made) { le.PutUint32(m.inode(fileIno, typeReg, 3, 6)[0x6c:], 1<<31) }, "has size -"},
		"inline data":           {func(m made) { le.PutUint32(m.inode(fileIno, typeReg, 3)[0x20:], flagInline) }, "inline"},
		"a huge directory":      {func(m made) { m.inode(rootInode, typeDir, maxDirBytes+1, 5) }, "a directory of"},
		"a directory outside":   {func(m made) { m.inode(rootInode, typeDir, madeBlock, 99) }, "block 99 is outside"},
		"an entry of nothing":   {func(m made) { le.PutUint16(m.block(5)[4:], 0) }, "broken directory"},
		"an entry over the end": {func(m made) { le.PutUint16(m.block(5)[4:], madeBlock+4) }, "broken directory"},
		"a name over its entry": {func(m made) { le.PutUint16(m.block(5)[4:], 8) }, "broken directory"},
		"a huge symlink":        {func(m made) { m.inode(fileIno, typeLink, 4097, 6) }, "a symlink of 4097 bytes"},
		"a symlink outside":     {func(m made) { m.inode(fileIno, typeLink, 100, 99) }, "block 99 is outside"},
		"a map outside":         {func(m made) { le.PutUint32(m.inode(fileIno, typeReg, 13*madeBlock)[0x28+12*4:], 99) }, "block 99 is outside"},
		"no extent tree":        {func(m made) { le.PutUint32(m.inode(fileIno, typeReg, 3, 6)[0x20:], flagExtents) }, "broken extent tree"},
	} {
		m := newMade()
		tc.change(m)
		if got, err := m.read(t, "f"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: read %q, %v; want %q", name, got, err, tc.want)
		}
	}
	// A name that would be a path.
	for _, name := range []string{"../x", "a\x00b", ""} {
		m := newMade()
		m.dir(5, name, fileIno)
		f, err := m.open()
		if err != nil {
			t.Fatal(err)
		}
		if l, err := f.ReadDir("/", 10); err == nil || len(l) != 0 {
			t.Errorf("the name %q was listed: %+v", name, l)
		}
	}
	m := newMade()
	m.dir(5, "f", 17)
	f, err := m.open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadDir("/", 10); err == nil {
		t.Error("listed a file with no inode")
	}
	// The image is cut: what is past the end is an error, not zeros.
	short := newMade()[:6*madeBlock]
	if _, err := short.read(t, "f"); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("an image cut short: %v", err)
	}
}

func TestStatAndKinds(t *testing.T) {
	for kind, want := range map[uint16]fs.FileMode{
		typeFifo: fs.ModeNamedPipe, typeChar: fs.ModeDevice | fs.ModeCharDevice, typeBlk: fs.ModeDevice, typeSock: fs.ModeSocket, typeReg: 0,
	} {
		m := newMade()
		m.inode(fileIno, kind|0o3640, 0)
		f, err := m.open()
		if err != nil {
			t.Fatal(err)
		}
		i, err := f.Stat("f")
		if err != nil || i.Mode != want|0o640|fs.ModeSetgid|fs.ModeSticky {
			t.Errorf("%#x is %v, %v", kind, i.Mode, err)
		}
		if _, err := f.Open("f"); (err == nil) != (kind == typeReg) {
			t.Errorf("open of %#x: %v", kind, err)
		}
	}
	f, err := newMade().open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Stat("none"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat of nothing: %v", err)
	}
}

// Files with the three levels of a block map, each with its first and its last
// block, and holes at every level.
func TestBlockMap(t *testing.T) {
	const per = madeBlock / 4
	m := newMade()
	i := m.inode(fileIno, typeReg, 0xffffffff)
	put := func(block, at int, to uint32) { le.PutUint32(m.block(block)[at*4:], to) }
	le.PutUint32(i[0x28+12*4:], 10)
	put(10, 0, 20)
	put(10, per-1, 21)
	le.PutUint32(i[0x28+13*4:], 11)
	put(11, per-1, 12)
	put(12, per-1, 22)
	le.PutUint32(i[0x28+14*4:], 13)
	put(13, 0, 14)
	put(14, 0, 15)
	put(15, 0, 23)
	f, err := m.open()
	if err != nil {
		t.Fatal(err)
	}
	node, err := f.inode(fileIno)
	if err != nil {
		t.Fatal(err)
	}
	double, triple := int64(12+per), int64(12+per+per*per)
	for n, want := range map[int64]int64{0: 0, 12: 20, 13: 0, double - 1: 21, double: 0, triple - 1: 22, triple: 23, triple + 1: 0, triple + per*per: 0} {
		if at, err := f.blockOf(node, n); err != nil || at != want {
			t.Errorf("block %d is at %d, %v; want %d", n, at, err, want)
		}
	}
	if at, err := f.blockOf(node, triple+per*per*per); err == nil {
		t.Errorf("a block past the map is at %d", at)
	}
}

// extentNode writes the header of a node and its entries, 12 bytes each.
func extentNode(b []byte, depth uint16, entries ...[]byte) {
	clear(b)
	le.PutUint16(b, 0xF30A)
	le.PutUint16(b[2:], uint16(len(entries)))
	le.PutUint16(b[6:], depth)
	for i, e := range entries {
		copy(b[12+12*i:], e)
	}
}

func extentLeaf(first uint32, count uint16, at uint32) []byte {
	b := make([]byte, 12)
	le.PutUint32(b, first)
	le.PutUint16(b[4:], count)
	le.PutUint32(b[8:], at)
	return b
}

func extentIndex(first, at uint32) []byte {
	b := make([]byte, 12)
	le.PutUint32(b, first)
	le.PutUint32(b[4:], at)
	return b
}

func TestExtentTree(t *testing.T) {
	tree := func(root func(b []byte), blocks func(m made)) (*FS, *inode) {
		m := newMade()
		i := m.inode(fileIno, typeReg, 1<<20)
		le.PutUint32(i[0x20:], flagExtents)
		root(i[0x28:][:60])
		if blocks != nil {
			blocks(m)
		}
		f, err := m.open()
		if err != nil {
			t.Fatal(err)
		}
		node, err := f.inode(fileIno)
		if err != nil {
			t.Fatal(err)
		}
		return f, node
	}
	f, i := tree(
		func(b []byte) { extentNode(b, 2, extentIndex(5, 10)) },
		func(m made) {
			extentNode(m.block(10), 1, extentIndex(5, 11), extentIndex(100, 12))
			extentNode(m.block(11), 0, extentLeaf(5, 3, 20), extentLeaf(10, 32768+2, 40)) // the second is preallocated
			extentNode(m.block(12), 0, extentLeaf(200, 1, 25))
		})
	for n, want := range map[int64]int64{0: 0, 4: 0, 5: 20, 7: 22, 8: 0, 10: 0, 11: 0, 99: 0, 100: 0, 200: 25, 201: 0} {
		if at, err := f.blockOf(i, n); err != nil || at != want {
			t.Errorf("block %d is at %d, %v; want %d", n, at, err, want)
		}
	}
	for name, tc := range map[string]struct {
		root   func(b []byte)
		blocks func(m made)
	}{
		"no magic":         {func([]byte) {}, nil},
		"too many entries": {func(b []byte) { extentNode(b, 0); le.PutUint16(b[2:], 5) }, nil},
		"too deep":         {func(b []byte) { extentNode(b, maxDepth+1, extentIndex(0, 10)) }, nil},
		"a loop":           {func(b []byte) { extentNode(b, 1, extentIndex(0, 10)) }, func(m made) { extentNode(m.block(10), 1, extentIndex(0, 10)) }},
		"a node of zeros":  {func(b []byte) { extentNode(b, 1, extentIndex(0, 10)) }, nil},
		"a node outside":   {func(b []byte) { extentNode(b, 1, extentIndex(0, 999)) }, nil},
	} {
		f, i := tree(tc.root, tc.blocks)
		if at, err := f.blockOf(i, 0); err == nil {
			t.Errorf("%s: found at %d", name, at)
		}
	}
}

func TestHasSuper(t *testing.T) {
	for g, want := range map[int64]bool{0: true, 1: true, 2: false, 3: true, 4: false, 5: true, 6: false, 7: true, 9: true, 15: false,
		21: false, 25: true, 27: true, 35: false, 49: true, 81: true, 125: true, 343: true, 344: false} {
		if hasSuper(g) != want {
			t.Errorf("group %d: %v", g, !want)
		}
	}
}

// Where the descriptors of a group are, with meta_bg from the second block of
// them on.
func TestDescriptorBlock(t *testing.T) {
	f := &FS{block: 1024, descSize: 64, firstData: 1, blocksPer: 8192}
	check := func(group, block, offset int64) {
		t.Helper()
		if b, o := f.descriptorBlock(group); b != block || o != offset {
			t.Errorf("group %d: block %d at %d, want %d at %d", group, b, o, block, offset)
		}
	}
	check(17, 1+1+1, 64)
	f.hasMetaBG, f.metaBG = true, 1
	check(15, 1+1, 15*64)
	check(17, 1+16*8192, 64)
	f.metaBG = 0
	check(1, 1+1, 64) // group 0 begins with the superblock
	f.descSize = 1024
	check(3, 1+3*8192+1, 0) // and group 3 has a copy
	check(4, 1+4*8192, 0)
}

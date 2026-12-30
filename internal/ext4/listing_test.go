package ext4

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"path"
	"slices"
	"strings"
	"testing"
)

// shuffled is an image with one directory, the root, whose names are in the
// order of l: 1 superblock, 2 descriptors, 3-130 inodes, then the directory.
func shuffled(l []dirent) made {
	const inodes, table, at = 1024, 3, 3 + 1024*128/madeBlock
	var dir []byte
	for len(l) > 0 {
		b, used := make([]byte, madeBlock), 0
		for len(l) > 0 {
			size := (8 + len(l[0].name) + 3) &^ 3
			if used+size > madeBlock {
				break
			}
			e := b[used:]
			le.PutUint32(e, l[0].inode)
			le.PutUint16(e[4:], uint16(size))
			e[6] = byte(len(l[0].name))
			copy(e[8:], l[0].name)
			if used += size; len(l) == 1 || used+(8+len(l[1].name)+3)&^3 > madeBlock {
				le.PutUint16(e[4:], uint16(size+madeBlock-used))
			}
			l = l[1:]
		}
		dir = append(dir, b...)
	}
	m := make(made, at*madeBlock+len(dir))
	copy(m, newMade()[:3*madeBlock])
	copy(m[at*madeBlock:], dir)
	sb := m.block(1)
	le.PutUint32(sb[0x0:], inodes)
	le.PutUint32(sb[0x4:], uint32(len(m)/madeBlock))
	le.PutUint32(sb[0x28:], inodes)
	le.PutUint32(sb[0xe0:], 0) // no journal
	for n := fileIno; n <= inodes; n++ {
		m.inode(n, typeReg|0o644, uint32(n))
	}
	root := m.inode(rootInode, typeDir|0o755, uint32(len(dir)))
	le.PutUint32(root[0x20:], flagExtents)
	extentNode(root[0x28:][:60], 0, extentLeaf(0, uint16(len(dir)/madeBlock), at))
	return m
}

// kept counts the blocks that a reader fetches when it keeps the last few, as
// that of a disk in a bucket does.
type kept struct {
	io.ReaderAt
	last    []int64
	fetched int
}

func (k *kept) ReadAt(p []byte, off int64) (int, error) {
	b := off / madeBlock
	if i := slices.Index(k.last, b); i >= 0 {
		k.last = slices.Delete(k.last, i, i+1)
	} else if k.fetched++; len(k.last) == 8 {
		k.last = k.last[1:]
	}
	k.last = append(k.last, b)
	return k.ReaderAt.ReadAt(p, off)
}

// A hash index leaves the names of a directory in no order of their inodes. The
// inode tables are read once all the same: far from the disk each time is a
// request.
func TestListingBudget(t *testing.T) {
	var l []dirent
	for n := fileIno; n <= 1024; n++ {
		l = append(l, dirent{fmt.Sprintf("name-%04d", n), uint32(n)})
	}
	rand.New(rand.NewSource(1)).Shuffle(len(l), func(a, b int) { l[a], l[b] = l[b], l[a] })
	m := shuffled(l)
	k := &kept{ReaderAt: bytes.NewReader(m)}
	f, err := Open(k, int64(len(m)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.ReadDir("/", len(l))
	if err != nil || len(got) != len(l) {
		t.Fatalf("%d entries, %v", len(got), err)
	}
	for i, d := range l {
		if got[i].Name != d.name || got[i].Path != "/"+d.name || got[i].Size != int64(d.inode) {
			t.Fatalf("entry %d is %+v, want %+v", i, got[i], d)
		}
	}
	blocks := len(m) / madeBlock
	t.Logf("%d entries in an image of %d blocks: %d fetched", len(l), blocks, k.fetched)
	if k.fetched > blocks+10 {
		t.Errorf("%d blocks fetched from an image of %d", k.fetched, blocks)
	}
}

// slowReadDir reads every inode when it meets its name.
func slowReadDir(f *FS, name string, limit int) ([]Info, error) {
	dir, _, err := f.resolve(name)
	if err != nil {
		return nil, err
	}
	out := []Info{}
	err = f.readDir(dir, func(d dirent) error {
		if d.name == "." || d.name == ".." {
			return nil
		}
		if strings.ContainsAny(d.name, "/\x00") || d.name == "" {
			return fmt.Errorf("ext4: inode %d has a broken directory", dir.num)
		}
		if len(out) == limit {
			return ErrTooMany
		}
		i, err := f.inode(d.inode)
		if err != nil {
			return err
		}
		out = append(out, i.info(path.Join("/"+name, d.name)))
		return nil
	})
	return out, err
}

func sameListing(t *testing.T, f *FS, name string, limit int) (failed bool) {
	t.Helper()
	want, wantErr := slowReadDir(f, name, limit)
	got, err := f.ReadDir(name, limit)
	if fmt.Sprint(err) != fmt.Sprint(wantErr) || !slices.Equal(got, want) {
		t.Fatalf("%s, limit %d: %d entries, %v; want %d, %v", name, limit, len(got), err, len(want), wantErr)
	}
	return err != nil
}

// The order in which inodes are read is not seen: not in the entries, and with
// what a guest can write on its disk, not in which of its lies is the error.
func TestListingInAnyOrder(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	failed := 0
	for range 500 {
		var l []dirent
		for n := range 1 + r.Intn(200) {
			l = append(l, dirent{fmt.Sprint("f", n), uint32(fileIno + r.Intn(1024-fileIno+1))}) // some twice
		}
		for range r.Intn(3) {
			d := &l[r.Intn(len(l))]
			switch r.Intn(5) {
			case 0:
				d.inode = 0 // not used
			case 1:
				d.inode = 1025 + r.Uint32()>>1
			case 2:
				d.name = "a/b"
			case 3:
				d.name = "."
			}
		}
		m := shuffled(l)
		for range r.Intn(3) {
			if n := l[r.Intn(len(l))].inode; n >= fileIno && n <= 1024 {
				le.PutUint32(m.inode(int(n), typeReg, 1)[0x20:], flagInline)
			}
		}
		if r.Intn(8) == 0 { // the size of a middle entry
			le.PutUint16(m.block(131 + r.Intn(len(m)/madeBlock-131))[4:], 5)
		}
		f, err := m.open()
		if err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int{0, 1, len(l) / 2, len(l) - 1, len(l), 1000} {
			if sameListing(t, f, "/", limit) && limit == 1000 {
				failed++
			}
		}
	}
	if failed < 100 || failed > 400 {
		t.Errorf("%d of 500 images are broken: the test says little", failed)
	}
	// Directories that a kernel wrote, with its hash index.
	for _, name := range []string{"new", "old"} {
		f := open(t, dirtyImage(t, name))
		for _, dir := range []string{"/", "many", "/new/deep"} {
			sameListing(t, f, dir, 1000)
			sameListing(t, f, dir, 100)
		}
		dir, _, err := f.resolve("many")
		if err != nil {
			t.Fatal(err)
		}
		var inodes []uint32
		if err := f.readDir(dir, func(d dirent) error { inodes = append(inodes, d.inode); return nil }); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: many has %d names, sorted by inode: %v", name, len(inodes), slices.IsSorted(inodes))
	}
}

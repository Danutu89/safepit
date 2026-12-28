package snapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testBlock is the block size of these tests: small, so files stay small.
const testBlock = 64 << 10

// newBlockS3 writes manifests of format 2: a block is an object. newPackS3
// (packs_test.go) writes the current ones.
func newBlockS3(t *testing.T, f *fakeS3) *S3 {
	t.Helper()
	cfg := testS3Config(f, t.TempDir())
	cfg.BlockSize = testBlock
	cfg.Parallel = 4
	cfg.PackSize = -1
	return NewS3(cfg)
}

// sparseFile makes a file of size bytes with data only in the given blocks
// (the rest is a hole), each block filled from seed.
func sparseFile(t *testing.T, dir, name string, size int64, blocks map[int64]int64) string {
	t.Helper()
	p := filepath.Join(dir, name)
	fh, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if err := fh.Truncate(size); err != nil {
		t.Fatal(err)
	}
	for i, seed := range blocks {
		if _, err := fh.WriteAt(blockData(seed, int(min(testBlock, size-i*testBlock))), i*testBlock); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func blockData(seed int64, n int) []byte {
	b := make([]byte, n)
	if seed == 0 {
		return b // written zeros: data on disk, nothing in it
	}
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func writeBlock(t *testing.T, path string, i, seed int64) {
	t.Helper()
	fh, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if _, err := fh.WriteAt(blockData(seed, testBlock), i*testBlock); err != nil {
		t.Fatal(err)
	}
}

func putFile(t *testing.T, s SnapshotStore, m *Manifest, prefix, name, path string, opt BlockOptions) BlockStats {
	t.Helper()
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	st, err := PutFile(context.Background(), s, m, prefix, name, fh, opt)
	if err != nil {
		t.Fatalf("PutFile %s%s: %v", prefix, name, err)
	}
	return st
}

func newManifest() *Manifest {
	return &Manifest{SandboxID: "sb", Runtime: "firecracker", Template: "base", CreatedAt: time.Now().UTC()}
}

func (f *fakeS3) sent() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.putBytes
}

func (f *fakeS3) keys(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.objects {
		if strings.HasPrefix(k, "snap/"+prefix) {
			out = append(out, strings.TrimPrefix(k, "snap/"))
		}
	}
	sortStrings(out)
	return out
}

func sameBytes(t *testing.T, got, want string) {
	t.Helper()
	a, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("%s differs from %s (%d and %d bytes)", got, want, len(a), len(b))
	}
}

func readAllGet(t *testing.T, s SnapshotStore, key string) ([]byte, error) {
	t.Helper()
	rc, err := s.Get(context.Background(), key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// TestBlocksSkipHolesAndZeros: a 4 MiB disk with three blocks of data, one
// of them all zeros, sends two blocks and the list; it comes back the same,
// through LocalPath and Get, with its holes.
func TestBlocksSkipHolesAndZeros(t *testing.T) {
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	dir := t.TempDir()
	const size = 4 << 20
	disk := sparseFile(t, dir, "rootfs.ext4", size, map[int64]int64{0: 1, 7: 0, 63: 2})

	m := newManifest()
	st := putFile(t, s, m, "sandboxes/sb/hibernate/", "rootfs", disk, BlockOptions{})
	if st.Size != size || st.SentBlocks != 2 || st.ZeroBlocks != 62 {
		t.Fatalf("stats %+v", st)
	}
	if sent := f.sent(); sent > 2*testBlock+4096 {
		t.Fatalf("sent %d bytes for 2 blocks of %d", sent, testBlock)
	}
	if m.Format != FormatBlocks || m.Parts["rootfs"] != "" || m.Blocks["rootfs"] != "sandboxes/sb/hibernate/rootfs.blocks" {
		t.Fatalf("manifest %+v", m)
	}
	if got := m.Part("rootfs"); got != "sandboxes/sb/hibernate/rootfs.blocks" {
		t.Fatalf("Part = %q", got)
	}

	p, err := s.LocalPath(m.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, disk)
	if alloc := allocated(t, p); alloc > 4*testBlock {
		t.Fatalf("restored file has %d bytes allocated, want holes", alloc)
	}
	b, err := readAllGet(t, s, m.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := os.ReadFile(disk); !bytes.Equal(b, want) {
		t.Fatalf("Get returned %d bytes that differ", len(b))
	}
}

// TestBlocksSecondSnapshotSendsOnlyTheChange: the same sandbox again after
// one block changed sends that block; the previous blocks stay until the
// new list is written, then go.
func TestBlocksSecondSnapshotSendsOnlyTheChange(t *testing.T) {
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	dir := t.TempDir()
	disk := sparseFile(t, dir, "rootfs.ext4", 2<<20, map[int64]int64{0: 1, 1: 2, 2: 3, 30: 4})
	ctx := context.Background()
	prefix := "sandboxes/sb/hibernate/"

	m := newManifest()
	putFile(t, s, m, prefix, "rootfs", disk, BlockOptions{})
	if err := PutManifest(ctx, s, prefix, m); err != nil {
		t.Fatal(err)
	}
	first := f.sent()

	writeBlock(t, disk, 1, 99)
	m2 := newManifest()
	st := putFile(t, s, m2, prefix, "rootfs", disk, BlockOptions{})
	if st.SentBlocks != 1 || st.KeptBlocks != 3 {
		t.Fatalf("second snapshot stats %+v", st)
	}
	if err := PutManifest(ctx, s, prefix, m2); err != nil {
		t.Fatal(err)
	}
	if delta := f.sent() - first; delta > testBlock+16<<10 {
		t.Fatalf("second snapshot sent %d bytes, want about one block", delta)
	}
	// The block that block 1 held before is no longer named: it is gone.
	if blocks := f.keys("sandboxes/sb/blocks/"); len(blocks) != 4 {
		t.Fatalf("blocks after the second snapshot: %v", blocks)
	}
	p, err := s.LocalPath(m2.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, disk)
}

// TestBlocksBase: blocks equal to the template's image are not sent with
// the sandbox; the image goes once to bases/<content id>/, and a node
// without it (or with another image under the same name) still restores.
func TestBlocksBase(t *testing.T) {
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	dir := t.TempDir()
	base := sparseFile(t, dir, "template.ext4", 2<<20, map[int64]int64{0: 10, 1: 11, 2: 12, 3: 13})
	disk := filepath.Join(dir, "rootfs.ext4")
	cloneFile(t, base, disk)
	if err := os.Truncate(disk, 4<<20); err != nil { // the sandbox's quota
		t.Fatal(err)
	}
	writeBlock(t, disk, 2, 50) // the sandbox changed one block of the image
	writeBlock(t, disk, 40, 51)

	m := newManifest()
	st := putFile(t, s, m, "sandboxes/a/hibernate/", "rootfs", disk, BlockOptions{Base: base})
	if st.BaseBlocks != 3 || st.SentBlocks != 2 || st.BaseSent < 4*testBlock {
		t.Fatalf("stats %+v", st)
	}
	if got := f.keys("sandboxes/a/blocks/"); len(got) != 2 {
		t.Fatalf("sandbox blocks %v, want the 2 it changed", got)
	}
	bases := f.keys("bases/")
	if len(bases) != 6 { // 4 blocks + the image's list + the mark that it is used
		t.Fatalf("base objects %v", bases)
	}

	// Another sandbox of the same image sends only its own blocks.
	disk2 := filepath.Join(dir, "rootfs2.ext4")
	cloneFile(t, base, disk2)
	writeBlock(t, disk2, 3, 60)
	before := f.sent()
	m2 := newManifest()
	st2 := putFile(t, s, m2, "sandboxes/b/hibernate/", "rootfs", disk2, BlockOptions{Base: base})
	if st2.BaseSent != 0 || st2.SentBlocks != 1 {
		t.Fatalf("second sandbox stats %+v", st2)
	}
	if delta := f.sent() - before; delta > testBlock+16<<10 {
		t.Fatalf("second sandbox sent %d bytes", delta)
	}

	// A node that never saw the image: the blocks come from bases/.
	other := newBlockS3(t, f)
	p, err := other.LocalPath(m.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, disk)

	// A node whose image of that name differs: each block is checked.
	changed := filepath.Join(t.TempDir(), "template.ext4")
	cloneFile(t, base, changed)
	writeBlock(t, changed, 0, 77)
	third := newBlockS3(t, f)
	third.HintBase(changed)
	p, err = third.LocalPath(m.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, disk)

	// A node with the image reads it locally.
	fourth := newBlockS3(t, f)
	fourth.HintBase(base)
	f.mu.Lock()
	for k := range f.gets {
		delete(f.gets, k)
	}
	f.mu.Unlock()
	p, err = fourth.LocalPath(m2.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, disk2)
	f.mu.Lock()
	for k, n := range f.gets {
		if strings.HasPrefix(k, "snap/bases/") && n > 0 {
			t.Errorf("downloaded %s although the image is here", k)
		}
	}
	f.mu.Unlock()
}

// TestBlocksOfATrimmedDisk: what a guest trims is a hole where the template's
// image has data. It comes back as zeros, not as what the image has there, also
// on a node that reads the image's blocks from its own copy; and a block that
// the snapshot before had goes away.
func TestBlocksOfATrimmedDisk(t *testing.T) {
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	dir := t.TempDir()
	const size = 1 << 20
	base := sparseFile(t, dir, "template.ext4", size, map[int64]int64{0: 1, 1: 2, 2: 3, 3: 4})
	prefix := "sandboxes/sb/hibernate/"
	put := func(disk string) (*Manifest, BlockStats) {
		m := newManifest()
		st := putFile(t, s, m, prefix, "rootfs", disk, BlockOptions{Base: base})
		if err := PutManifest(t.Context(), s, prefix, m); err != nil {
			t.Fatal(err)
		}
		return m, st
	}
	put(sparseFile(t, dir, "before.ext4", size, map[int64]int64{0: 1, 1: 2, 2: 3, 3: 4, 9: 5}))
	if own := f.keys("sandboxes/sb/blocks/"); len(own) != 1 {
		t.Fatalf("the sandbox has the blocks %v, want one", own)
	}

	// 1 and 9 are holes now, and so is half of 2.
	disk := sparseFile(t, dir, "after.ext4", size, map[int64]int64{0: 1, 3: 4})
	fh, err := os.OpenFile(disk, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteAt(blockData(3, testBlock)[:testBlock/2], 2*testBlock); err != nil {
		t.Fatal(err)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
	m, st := put(disk)
	if st.BaseBlocks != 2 || st.SentBlocks != 1 || st.ZeroBlocks != st.Blocks-3 {
		t.Errorf("stats %+v", st)
	}
	if own := f.keys("sandboxes/sb/blocks/"); len(own) != 1 {
		t.Errorf("the sandbox has the blocks %v, want only the new one", own)
	}
	for name, with := range map[string]bool{"a node with the image": true, "a node without it": false} {
		to := newBlockS3(t, f)
		if with {
			to.HintBase(base)
		}
		p, err := to.LocalPath(m.Part("rootfs"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sameBytes(t, p, disk)
		if n := allocated(t, p); n > 4*testBlock {
			t.Errorf("%s: %d bytes on disk, want holes", name, n)
		}
	}
}

// TestBlocksNoSharingBetweenSandboxes: the same data in two sandboxes is
// stored twice, each in its own space, and one's list can't name the
// other's blocks.
func TestBlocksNoSharingBetweenSandboxes(t *testing.T) {
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	dir := t.TempDir()
	disk := sparseFile(t, dir, "rootfs.ext4", 1<<20, map[int64]int64{0: 5, 1: 6})
	putFile(t, s, newManifest(), "sandboxes/a/hibernate/", "rootfs", disk, BlockOptions{})
	before := f.sent()
	st := putFile(t, s, newManifest(), "sandboxes/b/hibernate/", "rootfs", disk, BlockOptions{})
	if st.SentBlocks != 2 || f.sent()-before < 2*testBlock {
		t.Fatalf("b reused a's blocks: %+v", st)
	}
	if len(f.keys("sandboxes/a/blocks/")) != 2 || len(f.keys("sandboxes/b/blocks/")) != 2 {
		t.Fatalf("blocks: a %v b %v", f.keys("sandboxes/a/blocks/"), f.keys("sandboxes/b/blocks/"))
	}
	// b's blocks gone: b's list does not fall back on a's copies.
	for _, k := range f.keys("sandboxes/b/blocks/") {
		f.mu.Lock()
		delete(f.objects, "snap/"+k)
		f.mu.Unlock()
	}
	if _, err := readAllGet(t, newBlockS3(t, f), "sandboxes/b/hibernate/rootfs.blocks"); err == nil {
		t.Fatal("b restored without its blocks")
	}
}

// TestBlocksIntegrity: a changed, missing or cut block, or a cut list, is an
// error, never zeros.
func TestBlocksIntegrity(t *testing.T) {
	dir := t.TempDir()
	disk := sparseFile(t, dir, "rootfs.ext4", 1<<20, map[int64]int64{0: 5, 3: 6})
	key := "sandboxes/sb/hibernate/rootfs.blocks"
	setup := func(t *testing.T) (*fakeS3, string) {
		f := newFakeS3(t)
		putFile(t, newBlockS3(t, f), newManifest(), "sandboxes/sb/hibernate/", "rootfs", disk, BlockOptions{})
		blocks := f.keys("sandboxes/sb/blocks/")
		if len(blocks) != 2 {
			t.Fatalf("blocks %v", blocks)
		}
		return f, "snap/" + blocks[0]
	}
	cases := map[string]func(f *fakeS3, block string){
		"changed block": func(f *fakeS3, block string) {
			o := f.objects[block]
			o.data = append([]byte(nil), o.data...)
			o.data[100] ^= 1
			f.objects[block] = o
		},
		"cut block": func(f *fakeS3, block string) {
			o := f.objects[block]
			o.data = o.data[:len(o.data)-1]
			f.objects[block] = o
		},
		"missing block": func(f *fakeS3, block string) { delete(f.objects, block) },
		"cut list": func(f *fakeS3, block string) {
			o := f.objects["snap/"+key]
			o.data = o.data[:len(o.data)/2]
			f.objects["snap/"+key] = o
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			f, block := setup(t)
			f.mu.Lock()
			spoil(f, block)
			f.mu.Unlock()
			s := newBlockS3(t, f)
			if p, err := s.LocalPath(key); err == nil {
				t.Fatalf("LocalPath returned %s", p)
			}
			if _, err := readAllGet(t, s, key); err == nil {
				t.Fatal("Get read it all")
			}
			if left, _ := os.ReadDir(s.Config.CacheDir); len(left) > 0 {
				if n := countFiles(t, s.Config.CacheDir); n > 0 {
					t.Fatalf("%d files left in the cache", n)
				}
			}
		})
	}
}

// TestBlockIndexRejectsBadLists: lists that name blocks outside the file,
// out of order, twice, or with a bad hash are refused.
func TestBlockIndexRejectsBadLists(t *testing.T) {
	h := strings.Repeat("a", 64)
	for name, idx := range map[string]string{
		"newer format":              `{"format":3,"size":10,"block_size":65536,"blocks":[]}`,
		"no format":                 `{"size":10,"block_size":65536,"blocks":[]}`,
		"block past end":            `{"format":1,"size":65536,"block_size":65536,"blocks":[{"i":1,"h":"` + h + `"}]}`,
		"out of order":              `{"format":1,"size":262144,"block_size":65536,"blocks":[{"i":2,"h":"` + h + `"},{"i":1,"h":"` + h + `"}]}`,
		"twice":                     `{"format":1,"size":262144,"block_size":65536,"blocks":[{"i":1,"h":"` + h + `"},{"i":1,"h":"` + h + `"}]}`,
		"bad hash":                  `{"format":1,"size":262144,"block_size":65536,"blocks":[{"i":1,"h":"../../x"}]}`,
		"base unnamed":              `{"format":1,"size":262144,"block_size":65536,"blocks":[{"i":1,"h":"` + h + `","b":true}]}`,
		"odd block size":            `{"format":1,"size":262144,"block_size":1000,"blocks":[]}`,
		"negative size":             `{"format":1,"size":-1,"block_size":65536,"blocks":[]}`,
		"trailing data":             `{"format":1,"size":10,"block_size":65536,"blocks":[]} {}`,
		"packs before their format": `{"format":1,"size":65536,"block_size":65536,"packs":["` + h + `"],"blocks":[]}`,
		"frame before its format":   `{"format":1,"size":65536,"block_size":65536,"blocks":[{"i":0,"h":"` + h + `","p":1,"n":5}]}`,
		"bad pack id":               `{"format":2,"size":65536,"block_size":65536,"packs":["../x"],"blocks":[]}`,
		"unknown pack":              `{"format":2,"size":65536,"block_size":65536,"packs":["` + h + `"],"blocks":[{"i":0,"h":"` + h + `","p":2,"n":5}]}`,
		"negative pack":             `{"format":2,"size":65536,"block_size":65536,"packs":["` + h + `"],"blocks":[{"i":0,"h":"` + h + `","p":-1,"n":5}]}`,
		"empty frame":               `{"format":2,"size":65536,"block_size":65536,"packs":["` + h + `"],"blocks":[{"i":0,"h":"` + h + `","p":1}]}`,
		"huge frame":                `{"format":2,"size":65536,"block_size":65536,"packs":["` + h + `"],"blocks":[{"i":0,"h":"` + h + `","p":1,"n":99999}]}`,
		"negative place":            `{"format":2,"size":65536,"block_size":65536,"packs":["` + h + `"],"blocks":[{"i":0,"h":"` + h + `","p":1,"o":-1,"n":5}]}`,
		"far place":                 `{"format":2,"size":65536,"block_size":65536,"packs":["` + h + `"],"blocks":[{"i":0,"h":"` + h + `","p":1,"o":1099511627776,"n":5}]}`,
		"image block in a pack":     `{"format":2,"size":65536,"block_size":65536,"base":"` + h + `","packs":["` + h + `"],"blocks":[{"i":0,"h":"` + h + `","b":true,"p":1,"n":5}]}`,
	} {
		if _, err := parseBlockIndex([]byte(idx)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := parseBlockIndex([]byte(`{"format":1,"size":262144,"block_size":65536,"base":"` + h + `","blocks":[{"i":0,"h":"` + h + `","b":true},{"i":3,"h":"` + h + `"}]}`)); err != nil {
		t.Fatalf("good list refused: %v", err)
	}
}

// TestManifestFormats: a manifest of the old format still reads; one of a
// newer format is refused; a node of the old format refuses the new one
// instead of restoring a list of blocks as a disk.
func TestManifestFormats(t *testing.T) {
	ctx := context.Background()
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put := func(prefix, js string) {
		if _, err := d.Put(ctx, prefix+"manifest.json", strings.NewReader(js)); err != nil {
			t.Fatal(err)
		}
	}
	// As v0.1.0 writes it.
	put("old/", `{"sandbox_id":"sb","runtime":"firecracker","template":"base","created_at":"2026-12-01T00:00:00Z",
		"parts":{"mem":"old/mem","vmstate":"old/vmstate","rootfs":"old/rootfs"}}`)
	m, err := GetManifest(ctx, d, "old/")
	if err != nil {
		t.Fatal(err)
	}
	if m.Format != 0 || m.Part("mem") != "old/mem" || m.Part("rootfs") != "old/rootfs" {
		t.Fatalf("old manifest read as %+v", m)
	}
	if keys := m.Keys(); strings.Join(keys, ",") != "old/mem,old/rootfs,old/vmstate" {
		t.Fatalf("Keys = %v", keys)
	}

	put("newer/", `{"format":4,"sandbox_id":"sb","runtime":"firecracker","parts":{"vmstate":"newer/vmstate"}}`)
	if _, err := GetManifest(ctx, d, "newer/"); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("newer format: %v", err)
	}
	put("unmarked/", `{"sandbox_id":"sb","runtime":"firecracker","parts":{"vmstate":"unmarked/vmstate"},"blocks":{"mem":"unmarked/mem.blocks"}}`)
	if _, err := GetManifest(ctx, d, "unmarked/"); err == nil {
		t.Fatal("block lists without the format accepted")
	}
	put("outside/", `{"format":2,"sandbox_id":"sb","runtime":"firecracker","parts":{"vmstate":"outside/vmstate"},"blocks":{"mem":"elsewhere/mem.blocks"}}`)
	if _, err := GetManifest(ctx, d, "outside/"); err == nil {
		t.Fatal("block list outside the snapshot accepted")
	}

	// What a node of the new format writes for a Firecracker snapshot.
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	dir := t.TempDir()
	nm := newManifest()
	putFile(t, s, nm, "sandboxes/sb/hibernate/", "mem", sparseFile(t, dir, "mem", 1<<20, map[int64]int64{0: 1}), BlockOptions{})
	putFile(t, s, nm, "sandboxes/sb/hibernate/", "vmstate", sparseFile(t, dir, "state", 4096, map[int64]int64{0: 2}), BlockOptions{})
	putFile(t, s, nm, "sandboxes/sb/hibernate/", "rootfs", sparseFile(t, dir, "disk", 1<<20, map[int64]int64{0: 3}), BlockOptions{})
	b, err := json.Marshal(nm)
	if err != nil {
		t.Fatal(err)
	}
	// The old node's reading: its Manifest had no format and no blocks, and
	// its Firecracker restore needs mem, vmstate and rootfs among the parts.
	var old struct {
		Runtime string            `json:"runtime"`
		Parts   map[string]string `json:"parts"`
	}
	if err := json.Unmarshal(b, &old); err != nil {
		t.Fatal(err)
	}
	if old.Parts["mem"] != "" || old.Parts["rootfs"] != "" {
		t.Fatalf("an old node would restore these lists as files: %v", old.Parts)
	}
	if old.Parts["vmstate"] == "" || len(old.Parts) == 0 {
		t.Fatalf("parts %v", old.Parts) // vmstate is small: a plain blob
	}
}

// TestBlocksSweep: deleting a snapshot keeps the blocks another snapshot of
// the sandbox names and removes the rest, also those of an upload that
// stopped before its list; a list it can't read stops it.
func TestBlocksSweep(t *testing.T) {
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	ctx := context.Background()
	dir := t.TempDir()
	disk := sparseFile(t, dir, "rootfs.ext4", 1<<20, map[int64]int64{0: 1, 1: 2})
	hib, fork := "sandboxes/sb/hibernate/", "sandboxes/sb/fork/"
	m := newManifest()
	putFile(t, s, m, hib, "rootfs", disk, BlockOptions{})
	PutManifest(ctx, s, hib, m)
	writeBlock(t, disk, 1, 3)
	m2 := newManifest()
	putFile(t, s, m2, fork, "rootfs", disk, BlockOptions{})
	PutManifest(ctx, s, fork, m2)
	if got := f.keys("sandboxes/sb/blocks/"); len(got) != 3 {
		t.Fatalf("blocks %v", got)
	}

	// An upload that died after its blocks: nothing names them.
	orphan := blockKey("sandboxes/sb/", hashHex([]byte("orphan")), false)
	if _, err := s.Put(ctx, orphan, strings.NewReader("orphan")); err != nil {
		t.Fatal(err)
	}

	// The fork's prefix goes, as DeleteSnapshotPrefix does it.
	deletePrefix(t, s, fork)
	if err := s.Sweep(ctx, fork); err != nil {
		t.Fatal(err)
	}
	if got := f.keys("sandboxes/sb/blocks/"); len(got) != 2 {
		t.Fatalf("after the sweep %v", got)
	}
	p, err := newBlockS3(t, f).LocalPath(m.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); !bytes.Equal(b[testBlock:2*testBlock], blockData(2, testBlock)) {
		t.Fatal("the hibernation snapshot lost its block")
	}

	// A list it can't read: nothing is deleted.
	if _, err := s.Put(ctx, "sandboxes/sb/broken/rootfs.blocks", strings.NewReader("{")); err != nil {
		t.Fatal(err)
	}
	deletePrefix(t, s, hib)
	if err := s.Sweep(ctx, hib); err == nil {
		t.Fatal("sweep went on past a list it could not read")
	}
	if got := f.keys("sandboxes/sb/blocks/"); len(got) != 2 {
		t.Fatalf("blocks deleted anyway: %v", got)
	}

	// The whole sandbox: nothing of it is left, the image is not touched.
	deletePrefix(t, s, "sandboxes/sb/")
	if got := f.keys("sandboxes/sb/"); len(got) != 0 {
		t.Fatalf("left %v", got)
	}
}

// TestBlocksParallel: blocks go up several at a time, never more than
// Parallel.
func TestBlocksParallel(t *testing.T) {
	f := newFakeS3(t)
	f.putDelay = 20 * time.Millisecond
	s := newBlockS3(t, f)
	blocks := map[int64]int64{}
	for i := int64(0); i < 16; i++ {
		blocks[i] = i + 1
	}
	disk := sparseFile(t, t.TempDir(), "rootfs.ext4", 1<<20, blocks)
	putFile(t, s, newManifest(), "sandboxes/sb/hibernate/", "rootfs", disk, BlockOptions{})
	f.mu.Lock()
	most := f.maxInflight
	f.mu.Unlock()
	if most < 2 || most > s.Config.Parallel {
		t.Fatalf("%d PUTs at once, want 2..%d", most, s.Config.Parallel)
	}
}

// TestPutFileOnDisk: the disk store keeps whole files, in the old format.
func TestPutFileOnDisk(t *testing.T) {
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	disk := sparseFile(t, t.TempDir(), "rootfs.ext4", 1<<20, map[int64]int64{0: 1})
	m := newManifest()
	putFile(t, d, m, "sandboxes/sb/hibernate/", "rootfs", disk, BlockOptions{})
	if m.Format != 0 || m.Parts["rootfs"] != "sandboxes/sb/hibernate/rootfs" || len(m.Blocks) != 0 {
		t.Fatalf("manifest %+v", m)
	}
	p, err := d.LocalPath(m.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, disk)
}

func deletePrefix(t *testing.T, s SnapshotStore, prefix string) {
	t.Helper()
	infos, err := s.List(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range infos {
		if err := s.Delete(context.Background(), in.Key); err != nil {
			t.Fatal(err)
		}
	}
}

func cloneFile(t *testing.T, src, dst string) {
	t.Helper()
	if err := cloneOrCopyForTest(src, dst); err != nil {
		t.Fatal(err)
	}
}

func cloneOrCopyForTest(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := CopyFile(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func countFiles(t *testing.T, dir string) int {
	n := 0
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func hashHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// TestOpenBlockOptions: block_size and parallel come from the spec, and
// values the store can't use are refused.
func TestOpenBlockOptions(t *testing.T) {
	st, err := Open("s3://b/p?block_size=4194304&parallel=16", "")
	if err != nil {
		t.Fatal(err)
	}
	s := st.(*S3)
	if s.blockSize() != 4<<20 || s.parallel() != 16 {
		t.Fatalf("block size %d, parallel %d", s.blockSize(), s.parallel())
	}
	if st, _ := Open("s3://b/p", ""); st.(*S3).blockSize() != DefaultBlockSize || st.(*S3).parallel() != DefaultParallel ||
		st.(*S3).packSize() != DefaultPackSize || st.(*S3).pool.size != DefaultWorkers || st.(*S3).Config.NoLazyMemory {
		t.Fatal("defaults")
	}
	st, err = Open("s3://b/p?pack_size=16777216&workers=12&lazy_memory=false", "")
	if err != nil {
		t.Fatal(err)
	}
	if s := st.(*S3); s.packSize() != 16<<20 || s.pool.size != 12 || !s.Config.NoLazyMemory {
		t.Fatalf("pack size %d, workers %d, %+v", s.packSize(), s.pool.size, s.Config.NoLazyMemory)
	}
	if st, err := Open("s3://b/p?pack_size=0", ""); err != nil || st.(*S3).packSize() != 0 {
		t.Fatalf("no packs: %v", err)
	}
	for _, q := range []string{"block_size=1000", "block_size=0", "block_size=134217728", "parallel=0", "parallel=x", "parallel=65",
		"pack_size=1000", "pack_size=-1", "pack_size=134217728", "workers=0", "workers=2000", "lazy_memory=maybe"} {
		if _, err := Open("s3://b/p?"+q, ""); err == nil {
			t.Errorf("%s accepted", q)
		}
	}
}

// TestBlocksDeflated: blocks that deflate well are stored deflated, also
// those of the image, which a node that did not store it reads right; a
// spoiled deflated block is an error.
func TestBlocksDeflated(t *testing.T) {
	f := newFakeS3(t)
	dir := t.TempDir()
	text := bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog\n"), testBlock/44+1)[:testBlock]
	base := sparseFile(t, dir, "template.ext4", 1<<20, nil)
	disk := sparseFile(t, dir, "rootfs.ext4", 1<<20, nil)
	for _, p := range []string{base, disk} {
		fh, _ := os.OpenFile(p, os.O_WRONLY, 0)
		fh.WriteAt(text, 0)
		fh.WriteAt(append([]byte("base"), text[4:]...), testBlock)
		fh.Close()
	}
	fh, _ := os.OpenFile(disk, os.O_WRONLY, 0)
	fh.WriteAt(append([]byte("mine"), text[4:]...), 5*testBlock)
	fh.Close()

	a := newBlockS3(t, f)
	before := f.sent()
	st := putFile(t, a, newManifest(), "sandboxes/a/hibernate/", "rootfs", disk, BlockOptions{Base: base})
	if st.SentBlocks != 1 || st.BaseBlocks != 2 || f.sent()-before > testBlock/4 {
		t.Fatalf("stats %+v, sent %d", st, f.sent()-before)
	}
	if got := f.keys("sandboxes/a/blocks/"); len(got) != 1 || !strings.HasSuffix(got[0], ".z") {
		t.Fatalf("blocks %v", got)
	}
	// Another node, with the image stored by the first.
	b := newBlockS3(t, f)
	m := newManifest()
	if st := putFile(t, b, m, "sandboxes/b/hibernate/", "rootfs", disk, BlockOptions{Base: base}); st.BaseSent != 0 || st.BaseBlocks != 2 {
		t.Fatalf("second node stats %+v", st)
	}
	p, err := newBlockS3(t, f).LocalPath(m.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, disk)

	blocks := f.keys("sandboxes/b/blocks/")
	f.mu.Lock()
	o := f.objects["snap/"+blocks[0]]
	o.data = append([]byte(nil), o.data...)
	o.data[len(o.data)/2] ^= 0xff
	f.objects["snap/"+blocks[0]] = o
	f.mu.Unlock()
	if _, err := readAllGet(t, newBlockS3(t, f), m.Part("rootfs")); err == nil {
		t.Fatal("a spoiled deflated block was read")
	}
}

// FuzzParseBlockIndex: no list makes the parser panic, and what it accepts
// names only blocks inside the file, in order, under valid hashes.
func FuzzParseBlockIndex(f *testing.F) {
	h := strings.Repeat("0f", 32)
	f.Add([]byte(`{"format":1,"size":262144,"block_size":65536,"base":"` + h + `","blocks":[{"i":0,"h":"` + h + `","b":true,"z":true},{"i":3,"h":"` + h + `"}]}`))
	f.Add([]byte(`{"format":1,"size":0,"block_size":4096,"blocks":[]}`))
	f.Add([]byte(`{"format":2,"size":262144,"block_size":65536,"packs":["` + h + `"],"blocks":[{"i":0,"h":"` + h + `","p":1,"o":7,"n":9},{"i":3,"h":"` + h + `"}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		x, err := parseBlockIndex(b)
		if err != nil {
			return
		}
		last := int64(-1)
		for _, e := range x.Blocks {
			if e.I <= last || e.I*x.BlockSize >= x.Size || !isHash(e.Hash) || (e.Base && x.Base == "") {
				t.Fatalf("accepted %+v in %s", e, b)
			}
			if e.P != 0 && (e.P < 0 || e.P > len(x.Packs) || e.O < 0 || e.N <= 0 || e.Base) {
				t.Fatalf("accepted the place %+v in %s", e, b)
			}
			if n := x.length(e.I); n <= 0 || n > x.BlockSize {
				t.Fatalf("block %d has length %d", e.I, n)
			}
			last = e.I
		}
	})
}

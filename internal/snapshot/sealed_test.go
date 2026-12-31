package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func sealKey(seed int64) []byte { return blockData(seed, KeySize) }

func newSealS3(t *testing.T, f *fakeS3) *S3 {
	t.Helper()
	s := newPackS3(t, f)
	s.Config.PartSize = 8 << 20
	return s
}

func sealed(t *testing.T, s *S3, seed int64, space string) *Sealed {
	t.Helper()
	v, err := s.Seal(sealKey(seed), space)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

const sbSpace, sbPrefix = "sandboxes/sb/", "sandboxes/sb/hibernate/"

// sealedSnapshot stores a snapshot with every kind of object and returns the files
// that it was made of.
func sealedSnapshot(t *testing.T, s *S3, seed int64) (m *Manifest, mem string, state []byte) {
	t.Helper()
	v := sealed(t, s, 1, sbSpace).New()
	mem, state = packMem(t, seed, 8<<20, 4), blockData(seed+100, 3<<20+17)
	m = newManifest()
	putFile(t, v, m, sbPrefix, "mem", mem, BlockOptions{})
	m.Parts = map[string]string{"vmstate": sbPrefix + "vmstate"}
	if _, err := v.Put(t.Context(), sbPrefix+"vmstate", bytes.NewReader(state)); err != nil {
		t.Fatal(err)
	}
	if err := PutHotBlocks(t.Context(), v, sbPrefix+"mem.blocks", testBlock, []int64{3, 1}, nil, 10); err != nil {
		t.Fatal(err)
	}
	if err := PutManifest(t.Context(), v, sbPrefix, m); err != nil {
		t.Fatal(err)
	}
	return m, mem, state
}

// openSealed opens the snapshot with a key and reads all of it, in every way there is.
func openSealed(t *testing.T, s *S3, v *Sealed, prefix string) (mem, state []byte, err error) {
	t.Helper()
	ctx := t.Context()
	m, err := GetManifest(ctx, v, prefix)
	if err != nil {
		return nil, nil, err
	}
	if v, err = v.Of(m); err != nil {
		return nil, nil, err
	}
	if state, err = readAllGet(t, v, m.Part("vmstate")); err != nil {
		return nil, nil, err
	}
	if mem, err = readAllGet(t, v, m.Part("mem")); err != nil {
		return nil, nil, err
	}
	for name, want := range map[string][]byte{"mem": mem, "vmstate": state} {
		p, err := v.LocalPath(m.Part(name))
		if err != nil {
			return nil, nil, err
		}
		if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("LocalPath of %s gives something else than Get (%v)", name, err)
		}
	}
	paged, err := v.OpenPaged(ctx, m.Part("mem"))
	if err != nil {
		return nil, nil, err
	}
	defer paged.Close()
	lazy := make([]byte, len(mem))
	for _, i := range paged.Blocks() {
		if err := paged.Read(ctx, i, func(p []byte) error { copy(lazy[i*testBlock:], p); return nil }); err != nil {
			return nil, nil, err
		}
	}
	if !bytes.Equal(lazy, mem) {
		t.Fatal("lazy reads give something else than Get")
	}
	part, err := OpenPart(ctx, v, m.Part("mem"))
	if err != nil {
		return nil, nil, err
	}
	defer part.Close()
	some := make([]byte, 3*testBlock)
	if _, err := part.ReadAt(some, testBlock/2); err != nil || !bytes.Equal(some, mem[testBlock/2:][:len(some)]) {
		t.Fatalf("OpenPart gives something else than Get (%v)", err)
	}
	return mem, state, nil
}

func TestSealedRoundTrip(t *testing.T) {
	f := newFakeS3(t)
	m, mem, state := sealedSnapshot(t, newSealS3(t, f), 1)
	if m.Format != FormatSealed || !validRun(m.Run) {
		t.Fatalf("format %d, run %q", m.Format, m.Run)
	}
	want, _ := os.ReadFile(mem)
	s := newSealS3(t, f)
	v := sealed(t, s, 1, sbSpace)
	got, gotState, err := openSealed(t, s, v, sbPrefix)
	if err != nil || !bytes.Equal(got, want) || !bytes.Equal(gotState, state) {
		t.Fatalf("read again: %v", err)
	}
	if hot, size := HotBlocks(t.Context(), v, sbPrefix+"mem.blocks"); !slices.Equal(hot, []int64{3, 1}) || size != testBlock {
		t.Fatalf("hot blocks %v of %d", hot, size)
	}
	f.mu.Lock()
	f.noRanges = true
	f.mu.Unlock()
	s = newSealS3(t, f)
	if got, _, err = openSealed(t, s, sealed(t, s, 1, sbSpace), sbPrefix); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("without ranges: %v", err)
	}
}

// Packs are not a choice for a sealed snapshot: the name of a block that is an
// object of its own is the hash of what is in it.
func TestSealedAlwaysPacks(t *testing.T) {
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	s.Config.PartSize = 8 << 20
	_, mem, _ := sealedSnapshot(t, s, 1)
	if k := f.keys(sbSpace + "blocks/"); len(k) != 0 {
		t.Fatalf("%d blocks have their hash as a name", len(k))
	}
	want, _ := os.ReadFile(mem)
	if got, _, err := openSealed(t, s, sealed(t, s, 1, sbSpace), sbPrefix); err != nil || !bytes.Equal(got, want) {
		t.Fatal(err)
	}
}

// Whoever has the whole bucket finds nothing of the content, not even its hashes.
func TestSealedShowsNothing(t *testing.T) {
	f := newFakeS3(t)
	s := newSealS3(t, f)
	v := sealed(t, s, 1, sbSpace).New()
	const secret = "the password is correct horse battery staple"
	mem := filepath.Join(t.TempDir(), "mem")
	b := make([]byte, 2<<20)
	for i := 0; i < len(b); i += testBlock {
		rand.New(rand.NewSource(int64(i))).Read(b[i : i+testBlock/2])
		copy(b[i:], secret)
	}
	if err := os.WriteFile(mem, b, 0o600); err != nil {
		t.Fatal(err)
	}
	m := newManifest()
	m.Template = "a-template-with-a-name"
	putFile(t, v, m, sbPrefix, "mem", mem, BlockOptions{})
	m.Parts = map[string]string{"vmstate": sbPrefix + "vmstate"}
	if _, err := v.Put(t.Context(), sbPrefix+"vmstate", strings.NewReader(secret)); err != nil {
		t.Fatal(err)
	}
	if err := PutHotBlocks(t.Context(), v, sbPrefix+"mem.blocks", testBlock, []int64{3, 1}, nil, 10); err != nil {
		t.Fatal(err)
	}
	if err := PutManifest(t.Context(), v, sbPrefix, m); err != nil {
		t.Fatal(err)
	}
	hidden := []string{secret, "a-template-with-a-name", "created_at", `"blocks":[`, `"size"`, hashHex(b[:testBlock]), hashHex([]byte(secret))}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.objects) < 5 {
		t.Fatalf("only %d objects", len(f.objects))
	}
	for k, o := range f.objects {
		for _, h := range hidden {
			if bytes.Contains(o.data, []byte(h)) || strings.Contains(k, h) {
				t.Errorf("%s has %q", k, h)
			}
		}
		if bytes.Contains(o.data, sealKey(1)) {
			t.Errorf("%s has the key", k)
		}
	}
}

// Without the key, or with another one, there is an answer that says so.
func TestSealedNeedsTheKey(t *testing.T) {
	f := newFakeS3(t)
	s := newSealS3(t, f)
	m, _, _ := sealedSnapshot(t, s, 1)
	ctx := t.Context()
	if _, err := GetManifest(ctx, s, sbPrefix); !errors.Is(err, ErrNeedsKey) {
		t.Errorf("the manifest without a key: %v", err)
	}
	if _, err := s.Get(ctx, m.Part("mem")); !errors.Is(err, ErrNeedsKey) {
		t.Errorf("Get of the memory without a key: %v", err)
	}
	if _, err := s.LocalPath(m.Part("mem")); !errors.Is(err, ErrNeedsKey) {
		t.Errorf("LocalPath of the memory without a key: %v", err)
	}
	if _, err := s.OpenPaged(ctx, m.Part("mem")); !errors.Is(err, ErrNeedsKey) {
		t.Errorf("lazy memory without a key: %v", err)
	}
	other := sealed(t, s, 2, sbSpace)
	if _, err := GetManifest(ctx, other, sbPrefix); !errors.Is(err, ErrNotSealed) {
		t.Errorf("the manifest with another key: %v", err)
	}
	of, _ := other.Of(m)
	for name := range map[string]bool{"mem": true, "vmstate": true} {
		if _, err := readAllGet(t, of, m.Part(name)); !errors.Is(err, ErrNotSealed) {
			t.Errorf("%s with another key: %v", name, err)
		}
		if _, err := of.LocalPath(m.Part(name)); !errors.Is(err, ErrNotSealed) {
			t.Errorf("%s with another key, to a file: %v", name, err)
		}
	}
}

// A changed bucket is refused, whatever was changed: never a wrong byte.
func TestSealedChanged(t *testing.T) {
	f := newFakeS3(t)
	src := newSealS3(t, f)
	m, _, _ := sealedSnapshot(t, src, 1)
	f.mu.Lock()
	first := maps.Clone(f.objects)
	f.mu.Unlock()
	m2, mem, state := sealedSnapshot(t, src, 2)
	want, _ := os.ReadFile(mem)
	f.mu.Lock()
	second := maps.Clone(f.objects)
	f.mu.Unlock()
	key := func(k string) string { return "snap/" + k }
	list, vmstate, manifest := key(m2.Part("mem")), key(m2.Part("vmstate")), key(sbPrefix+"manifest.json")
	var packs []string
	for k := range second {
		if strings.Contains(k, "/packs/") {
			packs = append(packs, k)
		}
	}
	slices.Sort(packs)
	flip := func(k string, at int) func(map[string]fakeObject) {
		return func(o map[string]fakeObject) {
			b := bytes.Clone(o[k].data)
			b[(at+len(b))%len(b)] ^= 1
			o[k] = fakeObject{data: b, mod: time.Now()}
		}
	}
	cutTo := func(k string, n int) func(map[string]fakeObject) {
		return func(o map[string]fakeObject) { o[k] = fakeObject{data: o[k].data[:n], mod: time.Now()} }
	}
	header := bytes.IndexByte(second[list].data, '\n') + 1
	const piece = blobPiece + sealTag
	swapFrames := func(o map[string]fakeObject) {
		idx, err := (&seals{sealed(t, src, 1, sbSpace).k, m2.Run}).openList(m2.Part("mem"), bytes.Clone(o[list].data), false)
		if err != nil {
			t.Fatal(err)
		}
		// Two frames of the same length in one pack change places.
		for i, a := range idx.Blocks {
			for _, b := range idx.Blocks[i+1:] {
				if a.P == b.P && a.N == b.N {
					k := key(packKey(sbSpace, idx.Packs[a.P-1]))
					data := bytes.Clone(o[k].data)
					copy(data[a.O:], o[k].data[b.O:b.O+b.N])
					copy(data[b.O:], o[k].data[a.O:a.O+a.N])
					o[k] = fakeObject{data: data, mod: time.Now()}
					return
				}
			}
		}
		t.Fatal("no two frames of the same length")
	}
	for name, change := range map[string]func(map[string]fakeObject){
		"a bit of the manifest":      flip(manifest, -40),
		"a bit of the list":          flip(list, -1),
		"a bit of what is visible":   func(o map[string]fakeObject) { flip(list, bytes.Index(o[list].data, []byte(`"packs":["`))+12)(o) },
		"a bit of a pack":            flip(packs[0], 1000),
		"a bit of a blob":            flip(vmstate, blobHeader+5),
		"a bit of a blob's salt":     flip(vmstate, blobHeader-1),
		"frames that change places":  swapFrames,
		"a cut list":                 cutTo(list, header+100),
		"a cut pack":                 cutTo(packs[0], 1000),
		"a blob cut after a piece":   cutTo(vmstate, blobHeader+2*piece),
		"a blob cut in a piece":      cutTo(vmstate, blobHeader+piece+99),
		"a blob with only a header":  cutTo(vmstate, blobHeader),
		"a blob cut in its header":   cutTo(vmstate, 20),
		"an empty blob":              cutTo(vmstate, 0),
		"the older list":             func(o map[string]fakeObject) { o[list] = first[list] },
		"the older blob":             func(o map[string]fakeObject) { o[vmstate] = first[vmstate] },
		"the older manifest":         func(o map[string]fakeObject) { o[manifest] = first[manifest] },
		"the list as another object": func(o map[string]fakeObject) { o[vmstate] = o[list] },
		"pieces that change places": func(o map[string]fakeObject) {
			b := bytes.Clone(o[vmstate].data)
			copy(b[blobHeader:], o[vmstate].data[blobHeader+piece:blobHeader+2*piece])
			copy(b[blobHeader+piece:], o[vmstate].data[blobHeader:blobHeader+piece])
			o[vmstate] = fakeObject{data: b, mod: time.Now()}
		},
		"more after the blob": func(o map[string]fakeObject) {
			o[vmstate] = fakeObject{data: append(bytes.Clone(o[vmstate].data), o[vmstate].data[blobHeader:]...), mod: time.Now()}
		},
		"plain in the place of the blob": func(o map[string]fakeObject) { o[vmstate] = fakeObject{data: state, mod: time.Now()} },
	} {
		t.Run(name, func(t *testing.T) {
			f.mu.Lock()
			f.objects = maps.Clone(second)
			change(f.objects)
			f.mu.Unlock()
			s := newSealS3(t, f)
			_, _, err := openSealed(t, s, sealed(t, s, 1, sbSpace), sbPrefix)
			// A pack that ends early looks like a download that broke off, or has no such range.
			if !errors.Is(err, errCorrupt) && !(name == "a cut pack" && err != nil) {
				t.Fatalf("it gave %v", err)
			}
		})
	}
	f.mu.Lock()
	f.objects = maps.Clone(second)
	f.mu.Unlock()
	s := newSealS3(t, f)
	if got, gotState, err := openSealed(t, s, sealed(t, s, 1, sbSpace), sbPrefix); err != nil || !bytes.Equal(got, want) || !bytes.Equal(gotState, state) {
		t.Fatalf("unchanged: %v", err)
	}

	// All of an older snapshot is a good snapshot. Who knows which one it wants asks
	// for that one.
	f.mu.Lock()
	f.objects = maps.Clone(first)
	f.mu.Unlock()
	s = newSealS3(t, f)
	v := sealed(t, s, 1, sbSpace)
	if _, err := GetManifest(t.Context(), v.at(m2.Run), sbPrefix); !errors.Is(err, ErrNotSealed) {
		t.Fatalf("an older snapshot in the place of the new one: %v", err)
	}
	if got, err := GetManifest(t.Context(), v.at(m.Run), sbPrefix); err != nil || got.Run != m.Run {
		t.Fatal(err)
	}
}

// A plain snapshot does not pass for a sealed one, in whole or in part.
func TestSealedRefusesPlain(t *testing.T) {
	f := newFakeS3(t)
	s := newSealS3(t, f)
	m, _, _ := sealedSnapshot(t, s, 1)
	plain := newManifest()
	putFile(t, s, plain, sbPrefix, "mem", packMem(t, 9, 1<<20, 2), BlockOptions{})
	v, _ := sealed(t, s, 1, sbSpace).Of(m)
	if _, err := readAllGet(t, v, m.Part("mem")); !errors.Is(err, ErrNotSealed) {
		t.Errorf("a plain list: %v", err)
	}
	for _, run := range []string{"", m.Run} {
		plain.Run, plain.Format = run, FormatPacks
		b, _ := json.Marshal(plain)
		if err := putBytes(s, sbPrefix+"manifest.json", b); err != nil {
			t.Fatal(err)
		}
		if _, err := GetManifest(t.Context(), v, sbPrefix); !errors.Is(err, ErrNotSealed) {
			t.Errorf("a plain manifest with run %q: %v", run, err)
		}
	}
}

// The copy on the node is of one snapshot. The next one gets another, even if the
// bucket says that nothing changed.
func TestSealedCacheKnowsTheRun(t *testing.T) {
	f := newFakeS3(t)
	s := newSealS3(t, f)
	m1, _, state1 := sealedSnapshot(t, s, 1)
	v := sealed(t, s, 1, sbSpace)
	of1, _ := v.Of(m1)
	p, err := of1.LocalPath(m1.Part("vmstate"))
	if err != nil {
		t.Fatal(err)
	}
	gets := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.gets["snap/"+m1.Part("vmstate")] }
	before := gets()
	if _, err := of1.LocalPath(m1.Part("vmstate")); err != nil || gets() != before {
		t.Fatalf("a second look downloads it again (%v)", err)
	}
	if b, _ := os.ReadFile(p); !bytes.Equal(b, state1) {
		t.Fatal("the copy differs")
	}
	other := v.New()
	if _, err := other.LocalPath(m1.Part("vmstate")); !errors.Is(err, ErrNotSealed) {
		t.Fatalf("the copy of another run was given: %v", err)
	}
	wrong := sealed(t, s, 1, sbSpace)
	if _, err := wrong.LocalPath(m1.Part("vmstate")); err == nil {
		t.Fatal("a part without saying of which snapshot")
	}
}

// The first sealed snapshot after a plain one names nothing of it, and what was
// plain is deleted. The one after that sends only what changed.
func TestSealedAfterPlain(t *testing.T) {
	f := newFakeS3(t)
	s := newSealS3(t, f)
	mem := packMem(t, 1, 8<<20, 4)
	pm := newManifest()
	putFile(t, s, pm, sbPrefix, "mem", mem, BlockOptions{})
	if err := PutManifest(t.Context(), s, sbPrefix, pm); err != nil {
		t.Fatal(err)
	}
	old := f.keys(sbSpace + "packs/")
	save := func() BlockStats {
		v := sealed(t, s, 1, sbSpace).New()
		m := newManifest()
		st := putFile(t, v, m, sbPrefix, "mem", mem, BlockOptions{})
		if err := PutManifest(t.Context(), v, sbPrefix, m); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := save(); st.SentBlocks != 128 {
		t.Fatalf("the first sealed one sent %d blocks of 128", st.SentBlocks)
	}
	now := f.keys(sbSpace + "packs/")
	for _, k := range old {
		if slices.Contains(now, k) {
			t.Errorf("%s is plain and still there", k)
		}
	}
	writeBlock(t, mem, 7, 77)
	if st := save(); st.SentBlocks != 1 {
		t.Fatalf("the second one sent %d blocks", st.SentBlocks)
	}
	want, _ := os.ReadFile(mem)
	m, err := GetManifest(t.Context(), sealed(t, s, 1, sbSpace), sbPrefix)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := sealed(t, s, 1, sbSpace).Of(m)
	if got, err := readAllGet(t, v, m.Part("mem")); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("after reuse: %v", err)
	}
	// Another key finds nothing to use again.
	v = sealed(t, s, 2, sbSpace).New()
	if st := putFile(t, v, newManifest(), "sandboxes/sb/other/", "mem", mem, BlockOptions{}); st.SentBlocks != 128 {
		t.Fatalf("with another key: %d blocks sent", st.SentBlocks)
	}
}

// Cleaning up needs no key: it keeps what sealed lists name, images included.
func TestSealedSweepAndPruneWithoutAKey(t *testing.T) {
	f := newFakeS3(t)
	s := newSealS3(t, f)
	dir := t.TempDir()
	img := sparseFile(t, dir, "img", 4<<20, map[int64]int64{0: 1, 1: 2, 5: 3})
	disk := filepath.Join(dir, "disk")
	cloneFile(t, img, disk)
	writeBlock(t, disk, 9, 9)
	v := sealed(t, s, 1, sbSpace).New()
	m := newManifest()
	putFile(t, v, m, sbPrefix, "rootfs", disk, BlockOptions{Base: img})
	if err := PutManifest(t.Context(), v, sbPrefix, m); err != nil {
		t.Fatal(err)
	}
	junk := packKey(sbSpace, hashHex([]byte("junk")))
	if err := putBytes(s, junk, []byte("junk")); err != nil {
		t.Fatal(err)
	}
	other := newSealS3(t, f)
	if err := other.Sweep(t.Context(), sbSpace); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(f.keys(sbSpace), junk) {
		t.Error("the sweep left what nothing names")
	}
	f.mu.Lock()
	for k, o := range f.objects {
		o.mod = o.mod.Add(-100 * time.Hour)
		f.objects[k] = o
	}
	f.mu.Unlock()
	if r, err := other.PruneBases(t.Context(), PruneOptions{OlderThan: 48 * time.Hour, Delete: true}); err != nil || len(r) != 1 || r[0].State != BaseInUse {
		t.Fatalf("%+v, %v", r, err)
	}
	want, _ := os.ReadFile(disk)
	got, err := GetManifest(t.Context(), sealed(t, other, 1, sbSpace), sbPrefix)
	if err != nil {
		t.Fatal(err)
	}
	of, _ := sealed(t, other, 1, sbSpace).Of(got)
	if b, err := readAllGet(t, of, got.Part("rootfs")); err != nil || !bytes.Equal(b, want) {
		t.Fatalf("after cleaning up: %v", err)
	}
	// A header that cannot be read stops the sweep before it deletes.
	f.mu.Lock()
	f.objects["snap/"+m.Part("rootfs")] = fakeObject{data: []byte(`{"format":3,"run":"x"}` + "\n"), mod: time.Now()}
	n := len(f.objects)
	f.mu.Unlock()
	if err := other.Sweep(t.Context(), sbSpace); err == nil {
		t.Fatal("a sweep over a list with a bad header")
	}
	if f.mu.Lock(); len(f.objects) != n {
		t.Fatal("it deleted all the same")
	}
	f.mu.Unlock()
}

// A copy that starts from fork/ reads with the key for the way, and writes nothing
// about it outside of there.
func TestSealedForkSpace(t *testing.T) {
	f := newFakeS3(t)
	s := newSealS3(t, f)
	const fork = "sandboxes/sb/fork/"
	w := sealed(t, s, 5, fork).New()
	mem := packMem(t, 4, 2<<20, 4)
	m := newManifest()
	putFile(t, w, m, fork, "mem", mem, BlockOptions{})
	if err := PutManifest(t.Context(), w, fork, m); err != nil {
		t.Fatal(err)
	}
	n := len(f.keys(sbSpace))
	if err := PutHotBlocks(t.Context(), w, m.Part("mem"), testBlock, []int64{1}, nil, 10); err != nil {
		t.Fatalf("hot blocks of a copy: %v", err)
	}
	if len(f.keys(sbSpace)) != n {
		t.Fatal("hot blocks with the key for the way")
	}
	want, _ := os.ReadFile(mem)
	if got, err := readAllGet(t, w, m.Part("mem")); err != nil || !bytes.Equal(got, want) {
		t.Fatal(err)
	}
	// The copy's own sleep, with its own key, next to it.
	own := sealed(t, s, 6, sbSpace).New()
	om := newManifest()
	if st := putFile(t, own, om, sbPrefix, "mem", mem, BlockOptions{}); st.SentBlocks == 0 {
		t.Fatal("it named blocks that its key does not open")
	}
	if err := PutManifest(t.Context(), own, sbPrefix, om); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		v *Sealed
		m *Manifest
	}{{w, m}, {own, om}} {
		if got, err := readAllGet(t, x.v, x.m.Part("mem")); err != nil || !bytes.Equal(got, want) {
			t.Fatal(err)
		}
	}
}

func TestSealedStaysInItsSpace(t *testing.T) {
	f := newFakeS3(t)
	s := newSealS3(t, f)
	for _, space := range []string{"", "/", "sandboxes/sb", "sandboxes/../sb/", "bases/x/", "templates/x/", "sandboxes//"} {
		if _, err := s.Seal(sealKey(1), space); err == nil {
			t.Errorf("a view of %q", space)
		}
	}
	for _, key := range [][]byte{nil, make([]byte, 16), make([]byte, 33)} {
		if _, err := s.Seal(key, sbSpace); err == nil {
			t.Errorf("a key of %d bytes", len(key))
		}
	}
	v := sealed(t, s, 1, sbSpace).New()
	ctx := context.Background()
	const out = "sandboxes/other/hibernate/vmstate"
	if err := putBytes(s, out, []byte("x")); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{out, sbSpace + "../other/hibernate/vmstate"} {
		_, getErr := v.Get(ctx, key)
		_, putErr := v.Put(ctx, key, strings.NewReader("y"))
		_, statErr := v.Stat(ctx, key)
		_, pathErr := v.LocalPath(key)
		if getErr == nil || putErr == nil || statErr == nil || pathErr == nil || v.Delete(ctx, key) == nil || v.DeleteAll(ctx, []string{key})[key] == nil {
			t.Errorf("%s through the view of another space", key)
		}
	}
	if _, err := v.List(ctx, "sandboxes/other/"); err == nil {
		t.Error("a list of another space")
	}
	if len(f.keys("sandboxes/other/")) != 1 {
		t.Error("something of the other space is gone")
	}
}

// Keys must not end up in a log by way of %v.
func TestSealedPrintsNoKey(t *testing.T) {
	key := bytes.Repeat([]byte("K"), KeySize)
	v, err := NewS3(S3Config{Bucket: "b", Endpoint: "http://x"}).Seal(key, sbSpace)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []any{v, *v, v.k, *v.k, &seals{v.k, "r"}} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			if s := fmt.Sprintf(verb, x); strings.Contains(s, "KKKK") || strings.Contains(s, "75, 75") || strings.Contains(s, "75 75") || strings.Contains(s, "0x4b, 0x4b") {
				t.Errorf("%s of %T prints the key", verb, x)
			}
		}
	}
}

// A blob of every size around the pieces, read in odd steps.
func TestSealedBlobSizes(t *testing.T) {
	sl, err := sealed(t, NewS3(S3Config{Bucket: "b", Endpoint: "http://x"}), 1, sbSpace).New().sealsFor(sbPrefix + "x")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, 1, blobPiece - 1, blobPiece, blobPiece + 1, 2 * blobPiece, 2*blobPiece + 5} {
		want := blockData(3, n)
		r, err := sl.sealBlob("k", iotest.HalfReader(bytes.NewReader(want)))
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if pieces := max(1, (n+blobPiece-1)/blobPiece); len(b) != blobHeader+n+pieces*sealTag {
			t.Errorf("%d bytes became %d", n, len(b))
		}
		o, err := sl.openBlob("k", io.NopCloser(iotest.HalfReader(bytes.NewReader(b))))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(o); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%d bytes: %v", n, err)
		}
		if o, err = sl.openBlob("other", io.NopCloser(bytes.NewReader(b))); err == nil {
			if _, err = io.ReadAll(o); !errors.Is(err, ErrNotSealed) {
				t.Fatalf("%d bytes under another key: %v", n, err)
			}
		}
	}
	// What fails while it is read stays a failure of the source.
	broken := errors.New("broken")
	r, _ := sl.sealBlob("k", io.MultiReader(bytes.NewReader(make([]byte, 100)), iotest.ErrReader(broken)))
	if _, err := io.ReadAll(r); err != broken {
		t.Fatalf("a broken source: %v", err)
	}
}

// A download that breaks off is not a changed snapshot: it may be tried again.
func TestSealedBrokenDownload(t *testing.T) {
	f := newFakeS3(t)
	m, _, _ := sealedSnapshot(t, newSealS3(t, f), 1)
	s := newSealS3(t, f)
	next := s.client.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	s.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) { return cut(r, next) })
	v, _ := sealed(t, s, 1, sbSpace).Of(m)
	_, err := readAllGet(t, v, m.Part("vmstate"))
	if err == nil || errors.Is(err, errCorrupt) {
		t.Fatalf("a download that broke off: %v", err)
	}
}

// What anybody can put in the bucket never panics, and never opens.
func FuzzSealed(f *testing.F) {
	s := NewS3(S3Config{Bucket: "b", Endpoint: "http://x"})
	v, err := s.Seal(sealKey(1), sbSpace)
	if err != nil {
		f.Fatal(err)
	}
	v = v.at(strings.Repeat("ab", runSize)) // the same in every process of the fuzzer
	sl := &seals{v.k, v.run}
	const key = sbPrefix + "mem.blocks"
	hash := hashHex([]byte("x"))
	list, err := sl.encodeList(key, &blockIndex{Format: packIndexFormat, Size: testBlock, BlockSize: testBlock, Packs: []string{hash},
		Blocks: []blockEntry{{Hash: hash, P: 1, N: 100}}})
	if err != nil {
		f.Fatal(err)
	}
	r, _ := sl.sealBlob(key, strings.NewReader("blob"))
	blob, _ := io.ReadAll(r)
	manifest, err := v.encodeManifest(key, &Manifest{Runtime: "firecracker", Parts: map[string]string{"mem": key}})
	if err != nil {
		f.Fatal(err)
	}
	good := [][]byte{list, blob, manifest}
	for _, b := range good {
		f.Add(b)
		f.Add(b[:len(b)/2])
		f.Add(append(bytes.Clone(b), 0))
	}
	f.Add([]byte(`{"format":3}` + "\n"))
	f.Add([]byte(`{"format":4,"sealed":""}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		if x, err := sl.openList(key, bytes.Clone(b), true); err == nil && (len(x.Blocks) != 1 || x.Blocks[0].Hash != hash || x.Blocks[0].N != 100) {
			t.Fatal("opened a list that nobody sealed")
		}
		if o, err := sl.openBlob(key, io.NopCloser(bytes.NewReader(b))); err == nil {
			if got, err := io.ReadAll(o); err == nil && string(got) != "blob" {
				t.Fatal("opened a blob that nobody sealed")
			}
		}
		if m, err := v.decodeManifest(key, b); err == nil && (m.Run != v.run || m.Part("mem") != key) {
			t.Fatal("opened a manifest that nobody sealed")
		}
		parseBlockIndex(b)
	})
}

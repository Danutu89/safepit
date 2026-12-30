package runtime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

func tarListOf(t *testing.T, archive []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := writeTarList(&b, bytes.NewReader(archive)); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func putList(t *testing.T, store snapshot.SnapshotStore, key string, archive []byte) {
	t.Helper()
	if _, err := store.Put(t.Context(), key, bytes.NewReader(tarListOf(t, archive))); err != nil {
		t.Fatal(err)
	}
}

// randomLayer is an archive with everything that a layer can have, over a
// directory with some of the same names. dirs are paths worth asking about.
func randomLayer(t *testing.T, seed int64) (archive []byte, below string, dirs []string) {
	r := rand.New(rand.NewSource(seed))
	parts := []string{"a", "b", "c d", "é", "quo\"te", "new\nline", "back\\slash", "tab\t", strings.Repeat("long", 40), "\u2028", "..x"}
	pick := func() string { return parts[r.Intn(len(parts))] }
	name := func() string {
		p := pick()
		for r.Intn(3) > 0 {
			p += "/" + pick()
		}
		return p
	}
	below = t.TempDir()
	for range 25 {
		n := name()
		dirs = append(dirs, n)
		p := filepath.Join(below, n)
		os.MkdirAll(filepath.Dir(p), 0o755) // either may be impossible: a file is there
		switch r.Intn(4) {
		case 0:
			os.Symlink(name(), p)
		case 1:
			os.MkdirAll(p, 0o755)
		default:
			os.WriteFile(p, []byte(n), 0o640)
		}
	}
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	var files []string
	seen := map[string]bool{}
	for i := range 60 {
		n := name()
		for _, d := range parents(filepath.Dir(n)) {
			if !seen[d] && r.Intn(8) > 0 { // most of the time a directory comes before what is in it
				if err := tw.WriteHeader(&tar.Header{Name: "./" + d + "/", Typeflag: tar.TypeDir, Mode: 0o750}); err != nil {
					t.Fatal(err)
				}
			}
			seen[d] = true
		}
		if r.Intn(6) == 0 {
			n += "\xff\xfe" + string(rune('0'+r.Intn(3))) // not UTF-8
		}
		if seen[n] { // a hard link must name a file that is there once
			continue
		}
		seen[n] = true
		h := tar.Header{Name: "./" + n, Mode: int64(r.Intn(0o10000)), Uid: r.Intn(3000), Gid: r.Intn(3000), ModTime: time.Unix(r.Int63n(4e9)-1e9, r.Int63n(1e9)), Format: tar.FormatPAX}
		body := ""
		switch k := r.Intn(12); {
		case k < 3:
			h.Typeflag, h.Name = tar.TypeDir, h.Name+"/"
			if r.Intn(3) == 0 {
				h.PAXRecords = map[string]string{opaqueDir: "y"}
			}
		case k < 4:
			h.Typeflag = tar.TypeChar // a whiteout
		case k < 5:
			h.Typeflag, h.Devmajor, h.Devminor = tar.TypeChar, 1, 3
		case k < 7:
			h.Typeflag, h.Linkname = tar.TypeSymlink, []string{"", "/", "../"}[r.Intn(3)]+name()
		case k < 9 && len(files) > 0:
			h.Typeflag, h.Linkname = tar.TypeLink, files[r.Intn(len(files))]
		default:
			h.Typeflag, body = tar.TypeReg, strings.Repeat("x", r.Intn(3000))
			files = append(files, h.Name)
		}
		h.Size = int64(len(body))
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("entry %d: %+v: %v", i, h, err)
		}
		io.WriteString(tw, body)
		dirs = append(dirs, n)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, d := range slices.Clone(dirs) {
		dirs = append(dirs, filepath.Dir(d), d+"/"+pick())
	}
	slices.Sort(dirs)
	return b.Bytes(), below, append(slices.Compact(dirs), "/", "none")
}

// The list and the archive give the same answers, errors included.
func TestTarListIsTheArchive(t *testing.T) {
	d := diskStore(t)
	asked, found := 0, 0
	for seed := range int64(3) {
		archive, below, dirs := randomLayer(t, seed)
		if _, err := d.Put(t.Context(), "s/a.tar", bytes.NewReader(archive)); err != nil {
			t.Fatal(err)
		}
		putList(t, d, "s/a.list", archive)
		for i, dir := range dirs {
			for _, below := range []string{below, ""} {
				for _, limit := range []int{100, 2}[:1+i%2] {
					want, wantErr := tarFiles(t.Context(), d, "s/a.tar", below, dir, limit)
					got, err := listedFiles(t.Context(), d, "s/a.list", "none", below, dir, limit)
					if !reflect.DeepEqual(got, want) || fmt.Sprint(err) != fmt.Sprint(wantErr) {
						t.Fatalf("seed %d, %q: the list has %+v, %v; the archive %+v, %v", seed, dir, got, err, want, wantErr)
					}
					if asked++; len(want) > 0 {
						found++
					}
				}
			}
		}
	}
	if found < asked/10 {
		t.Errorf("only %d of %d directories had files", found, asked)
	}
}

// A list that is cut, damaged or something else is as if there were none.
func TestBadTarList(t *testing.T) {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: "./d/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	for i := range 9 {
		if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("./d/f%d", i), Typeflag: tar.TypeReg, Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	list := tarListOf(t, b.Bytes())
	zipped := func(s string) []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		io.WriteString(w, s)
		w.Close()
		return b.Bytes()
	}
	bad := map[string][]byte{
		"empty": {}, "text": []byte("no list"), "the archive": b.Bytes(), "zipped text": zipped("no list\n"), "no name": zipped(`{"t":48,"m":420}` + "\n"),
		"a name that isn't quoted": zipped(`{"n":"d/f","t":48}` + "\n"), "one huge line": zipped(strings.Repeat("a", maxListLine)),
		"more after it": append(slices.Clone(list), "more"...), "a second one": append(slices.Clone(list), zipped("more\n")...),
	}
	// It has too many files long before the end, where the checksum is wrong.
	many := `{"n":"\"./d/\"","t":53}` + "\n"
	for i := range 100 {
		many += fmt.Sprintf(`{"n":"\"./d/x%d\"","t":48}`+"\n", i)
	}
	wrong := zipped(many)
	wrong[len(wrong)-8] ^= 1
	bad["other files and a wrong checksum"] = wrong
	for i := range list {
		bad[fmt.Sprintf("the first %d of %d bytes", i, len(list))] = list[:i]
		for _, bit := range []byte{1, 0x80} {
			c := slices.Clone(list)
			c[i] ^= bit
			bad[fmt.Sprintf("byte %d ^ %#x", i, bit)] = c
		}
	}
	d := diskStore(t)
	if _, err := d.Put(t.Context(), "s/a.tar", bytes.NewReader(b.Bytes())); err != nil {
		t.Fatal(err)
	}
	check := func(what string) {
		t.Helper()
		if got, err := listedFiles(t.Context(), d, "s/a.list", "s/a.tar", "", "d", 20); err != nil || names(got) != "f0 f1 f2 f3 f4 f5 f6 f7 f8" {
			t.Errorf("%s: %q, %v", what, names(got), err)
		}
		if _, err := listedFiles(t.Context(), d, "s/a.list", "s/a.tar", "", "d", 3); !errors.Is(err, ErrTooManyFiles) {
			t.Errorf("%s: over the limit: %v", what, err)
		}
	}
	check("no such blob")
	for what, list := range bad {
		if _, err := d.Put(t.Context(), "s/a.list", bytes.NewReader(list)); err != nil {
			t.Fatal(err)
		}
		check(what)
	}
}

// What comes from a store unpacks to no more than a real list may have.
func TestTarListIsBounded(t *testing.T) {
	old := maxList
	maxList = 1 << 20
	defer func() { maxList = old }()
	line := `{"n":"\"f\"","t":48}` + "\n"
	for n, want := range map[int]bool{maxList/len(line) - 1: true, maxList/len(line) + 2: false, 20 * maxList / len(line): false} {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		io.WriteString(w, strings.Repeat(line, n))
		w.Close()
		got := 0
		err := readTarList(t.Context(), b.Bytes(), func(*tar.Header) error { got++; return nil })
		if (err == nil) != want || !want && !errors.Is(err, errBadList) || got > maxList/len(line)+1 {
			t.Errorf("a list of %d files: %d read, %v", n, got, err)
		}
	}
	// And no such list is made: it would only be fetched for nothing.
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for i := range 20000 {
		if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("a/rather/long/name/%d", i), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	if err := writeTarList(io.Discard, &b); !errors.Is(err, errBadList) {
		t.Errorf("a list over the limit: %v", err)
	}
}

// saveGVisor is a GVisor whose sandbox "src" has changed what is in upper.
func saveGVisor(t *testing.T, upper []byte) *GVisor {
	base := shortTempDir(t, "spgv-")
	rootfs := filepath.Join(base, "templates", "base", "rootfs")
	if err := errors.Join(os.MkdirAll(filepath.Join(rootfs, "sbin"), 0o755), os.WriteFile(filepath.Join(rootfs, "sbin/guest-agent"), []byte("agent"), 0o755)); err != nil {
		t.Fatal(err)
	}
	g := &GVisor{Runsc: "/usr/bin/runsc", DataDir: filepath.Join(base, "containers"), TemplatesDir: filepath.Join(base, "templates")}
	g.Run = (&fakeRunsc{onRun: func(args ...string) error {
		startFakeAgent(t, args)
		if i := slices.Index(args, "--file"); i > 0 && slices.Contains(args, "tar") {
			return os.WriteFile(args[i+1], upper, 0o600)
		}
		if p := argValue(args, "--image-path"); p != "" && slices.Contains(args, "checkpoint") {
			return os.WriteFile(filepath.Join(p, "state"), []byte("state"), 0o600)
		}
		return nil
	}}).run
	if _, err := g.Create(t.Context(), Spec{ID: "src", Template: "base"}); err != nil {
		t.Fatal(err)
	}
	return g
}

// upperOf is an archive of n files with size bytes each.
func upperOf(t *testing.T, n, size int) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Name: "./app/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(body)
	for i := range n {
		if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("./app/f%d", i), Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(size)}); err != nil {
			t.Fatal(err)
		}
		tw.Write(body)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A listing of a snapshot in a bucket reads the names, not the contents.
func TestGVisorListingBudget(t *testing.T) {
	const budget = 8 << 10 // for 500 files of 20 KB
	g := saveGVisor(t, upperOf(t, 500, 20<<10))
	tree := t.TempDir()
	if err := errors.Join(os.Mkdir(filepath.Join(tree, "app"), 0o755), os.WriteFile(filepath.Join(tree, "app/big"), make([]byte, 4<<20), 0o644)); err != nil {
		t.Fatal(err)
	}
	bucket, open := newFakeS3(t)
	for name, save := range map[string]func(store snapshot.SnapshotStore) (*snapshot.Manifest, error){
		"root only": func(s snapshot.SnapshotStore) (*snapshot.Manifest, error) {
			return g.Save(t.Context(), "src", s, "snapshots/r/", SaveOptions{RootOnly: true})
		},
		"with memory": func(s snapshot.SnapshotStore) (*snapshot.Manifest, error) {
			return g.Save(t.Context(), "src", s, "snapshots/m/", SaveOptions{})
		},
		"image": func(s snapshot.SnapshotStore) (*snapshot.Manifest, error) {
			return g.SaveTree(t.Context(), tree, Spec{}, s, "snapshots/i/")
		},
	} {
		m, err := save(open())
		if err != nil {
			t.Fatal(name, err)
		}
		store := open() // a node that has nothing of it yet
		bucket.mu.Lock()
		bucket.gets, bucket.sent = 0, 0
		bucket.mu.Unlock()
		l, err := g.SnapshotFiles(t.Context(), store, m, "/app", 1000)
		if err != nil || len(l) != 500 && len(l) != 1 {
			t.Fatalf("%s: %d files, %v", name, len(l), err)
		}
		if bucket.sent > budget || bucket.gets != 1 {
			t.Errorf("%s: a listing took %d bytes in %d requests, more than its budget of %d in 1", name, bucket.sent, bucket.gets, budget)
		}
		old := *m
		old.Parts = map[string]string{gvUpperPart: m.Part(gvUpperPart)}
		if want, err := g.SnapshotFiles(t.Context(), store, &old, "/app", 1000); err != nil || !reflect.DeepEqual(l, want) {
			t.Errorf("%s: the list has %+v, the archive %+v, %v", name, l, want, err)
		}
	}
}

// Whatever happens to the list, the snapshot is as good as before there was one.
func TestSaveWithoutAList(t *testing.T) {
	bucket, open := newFakeS3(t)
	for name, tc := range map[string]struct {
		upper []byte
		opt   SaveOptions
		no    string // the key that the bucket refuses
	}{
		"fork":                      {upperOf(t, 3, 10), SaveOptions{ForFork: true}, ""},
		"an archive that is broken": {[]byte("no archive at all, but the snapshot has it"), SaveOptions{RootOnly: true}, ""},
		"no list stored":            {upperOf(t, 3, 10), SaveOptions{RootOnly: true}, gvUpperList},
	} {
		bucket.mu.Lock()
		clear(bucket.objects)
		bucket.refuse = func(method, key string) bool { return tc.no != "" && strings.HasSuffix(key, tc.no) }
		bucket.mu.Unlock()
		m, err := saveGVisor(t, tc.upper).Save(t.Context(), "src", open(), "snapshots/a/", tc.opt)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if m.Part(gvUpperList) != "" || bucket.has(gvUpperList) {
			t.Errorf("%s: there is a list: %+v", name, m)
		}
	}
}

// slowList is a store where the list takes until its context ends, and the
// archive fails.
type slowList struct {
	snapshot.SnapshotStore
	begun, ended chan struct{}
}

func (s slowList) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	if !strings.HasSuffix(key, gvUpperList) {
		io.Copy(io.Discard, r)
		<-s.begun
		return 0, errors.New("full")
	}
	close(s.begun)
	<-ctx.Done()
	time.Sleep(50 * time.Millisecond)
	close(s.ended)
	return 0, ctx.Err()
}

// After a save that failed the node deletes what it left: nothing may come later.
func TestFailedSaveLeavesNoListBehind(t *testing.T) {
	g := saveGVisor(t, upperOf(t, 3, 10))
	for name, save := range map[string]func(s snapshot.SnapshotStore) error{
		"save": func(s snapshot.SnapshotStore) error {
			_, err := g.Save(t.Context(), "src", s, "snapshots/a/", SaveOptions{})
			return err
		},
		"image": func(s snapshot.SnapshotStore) error {
			_, err := g.SaveTree(t.Context(), t.TempDir(), Spec{}, s, "snapshots/a/")
			return err
		},
	} {
		s := slowList{diskStore(t), make(chan struct{}), make(chan struct{})}
		if err := save(s); err == nil {
			t.Errorf("%s: no error", name)
		}
		select {
		case <-s.ended:
		default:
			t.Errorf("%s: it returned while the list was still being stored", name)
		}
	}
}

func BenchmarkTarList(b *testing.B) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for i := range 20000 {
		_ = tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("./workspace/app/node_modules/p%d/f%d.js", i/50, i), Typeflag: tar.TypeReg, Mode: 0o644, Size: 512, ModTime: time.Unix(1.7e9+int64(i%977), 0)})
		tw.Write(make([]byte, 512))
	}
	tw.Close()
	var list bytes.Buffer
	if err := writeTarList(&list, bytes.NewReader(buf.Bytes())); err != nil {
		b.Fatal(err)
	}
	b.Run("write", func(b *testing.B) {
		b.ReportAllocs()
		b.ReportMetric(float64(list.Len()), "bytes")
		for range b.N {
			if err := writeTarList(io.Discard, bytes.NewReader(buf.Bytes())); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("read", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if err := readTarList(b.Context(), list.Bytes(), func(*tar.Header) error { return nil }); err != nil {
				b.Fatal(err)
			}
		}
	})
}

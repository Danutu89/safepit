//go:build linux || darwin

package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

// guestBox is the sandbox sb1: a guest agent whose files are under root. An old
// one knows neither archives nor trees.
type guestBox struct {
	root     string
	old      atomic.Bool
	archives atomic.Int64 // that were asked for or sent, answered or not
	requests atomic.Int64
	far      bool // an archive takes a while to come
}

func startGuestBox(t *testing.T, old bool) *guestBox {
	t.Helper()
	setupTestHome(t)
	b := &guestBox{root: t.TempDir()}
	b.old.Store(old)
	g, err := guest.New(guest.Config{Root: b.root, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	h := http.StripPrefix("/v1/sandboxes/sb1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/files") {
			return // wakeAhead
		}
		b.requests.Add(1)
		if isArchive(r) {
			b.archives.Add(1)
			if b.old.Load() {
				http.NotFound(w, r)
				return
			}
			if b.far {
				time.Sleep(20 * time.Millisecond)
			}
		}
		r.URL.Path = "/v1" + r.URL.Path
		if b.old.Load() {
			q := r.URL.Query()
			q.Del("tree")
			r.URL.RawQuery = q.Encode()
		}
		g.ControlHandler().ServeHTTP(w, r)
	}))
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.Close(); g.Close() })
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	captureCLI(t, nil)
	return b
}

func testClient(t *testing.T) *client.Client {
	t.Helper()
	c, err := client.New(client.Config{BaseURL: os.Getenv("SAFEPIT_URL"), APIKey: "sp_k"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// treeIn is all that is in dir: names, modes, contents.
func treeIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if out[rel] = info.Mode().String(); info.Mode().IsRegular() {
			data, _ := readWithMode(t, p)
			out[rel] += fmt.Sprintf(" %q", data)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func sameTree(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if maps.Equal(got, want) {
		return
	}
	for p := range want {
		if got[p] != want[p] {
			t.Errorf("%s: %q is %.100q, want %.100q", what, p, got[p], want[p])
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("%s: %q is too much", what, p)
		}
	}
}

// anyTree makes a tree of all that a copy meets.
func anyTree(t *testing.T, r *rand.Rand, dir string) {
	t.Helper()
	var files []string
	var fill func(dir string, depth int)
	fill = func(dir string, depth int) {
		for i := range r.IntN(12) {
			name := []string{"f", "a b", "new\nline", "é", " ", "-r", "#?%&=+", ".hidden", "\xff\xfe", strings.Repeat("long", 60)}[r.IntN(10)] + fmt.Sprint(i)
			p := filepath.Join(dir, name)
			switch k := r.IntN(12); {
			case k < 6:
				size := []int{0, 1, 511, 512, 3000, 70_000, proto.ArchiveFileSize, proto.ArchiveFileSize + 1}[r.IntN(8)]
				data := make([]byte, size)
				for i := range data {
					data[i] = byte(r.Uint32())
				}
				if os.WriteFile(p, data, 0o600) == nil { // some disks refuse some names
					os.Chmod(p, []os.FileMode{0o644, 0o755, 0o400, 0o600, 0o666, 0o4711}[r.IntN(6)]|0o400)
					files = append(files, p)
				}
			case k < 8 && depth < 4:
				if os.Mkdir(p, 0o755) == nil {
					fill(p, depth+1)
					os.Chmod(p, []os.FileMode{0o755, 0o700, 0o555, 0o1777}[r.IntN(4)])
				}
			case k == 8:
				os.Symlink([]string{"f0", "nothing", "/etc/passwd", "..", "."}[r.IntN(5)], p)
			case k == 9 && len(files) > 0:
				os.Link(files[r.IntN(len(files))], p)
			case k == 10:
				syscall.Mkfifo(p, 0o644)
			}
		}
	}
	fill(dir, 0)
	t.Cleanup(func() { makeWritable(dir) })
}

func makeWritable(dir string) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			os.Chmod(p, 0o755)
		}
		return nil
	})
}

// Archives change nothing about what a copy makes of a tree.
func TestCpArchivesAreCopies(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			tree := t.TempDir()
			anyTree(t, rand.New(rand.NewPCG(seed, 1)), tree)
			var up, down [2]map[string]string
			var errs [2]string
			for i := range 2 {
				b := startGuestBox(t, i == 0)
				if err := cmdCp([]string{"-r", tree + "/", "sb1:/up"}); err != nil {
					t.Fatalf("upload: %v", err)
				}
				if up[i] = map[string]string{}; b.exists("up") {
					up[i] = treeIn(t, filepath.Join(b.root, "up"))
				}
				// From the tree itself, which has more than an upload leaves.
				if err := os.Rename(tree, filepath.Join(b.root, "down")); err != nil {
					t.Fatal(err)
				}
				out := filepath.Join(t.TempDir(), "out")
				t.Cleanup(func() { makeWritable(out) })
				if err := cmdCp([]string{"-r", "sb1:/down", out}); err != nil {
					errs[i] = err.Error() // a name that JSON can't have
				}
				down[i] = treeIn(t, out)
				if err := os.Rename(filepath.Join(b.root, "down"), tree); err != nil {
					t.Fatal(err)
				}
				if i == 1 && len(up[i]) > 9 && b.archives.Load() < 2 {
					t.Error("no archives")
				}
			}
			sameTree(t, "upload", up[1], up[0])
			if (errs[0] == "") != (errs[1] == "") {
				t.Errorf("download: %q, file by file %q", errs[1], errs[0])
			}
			if errs[0] == "" {
				sameTree(t, "download", down[1], down[0])
			}
		})
	}
}

func (b *guestBox) exists(name string) bool {
	_, err := os.Stat(filepath.Join(b.root, name))
	return err == nil
}

// What can't be copied gives the same error either way, and what is left is
// whole files.
func TestCpArchivesFailAlike(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may read and write everything")
	}
	tree := func(t *testing.T, dir string) {
		t.Helper()
		for i := range 30 {
			if err := os.MkdirAll(filepath.Join(dir, "d"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "d", fmt.Sprintf("f%02d", i)), fmt.Sprint("new ", i), 0o644)
		}
	}
	for name, tc := range map[string]struct {
		up   bool
		prep func(t *testing.T, src, dst string)
		want string
	}{
		"unreadable here":                 {true, func(t *testing.T, src, dst string) { os.Chmod(src+"/d/f07", 0) }, "permission denied"},
		"unreadable there":                {false, func(t *testing.T, src, dst string) { os.Chmod(src+"/d/f07", 0) }, "permission denied"},
		"an unreadable directory there":   {false, func(t *testing.T, src, dst string) { os.Chmod(src+"/d", 0) }, "permission denied"},
		"a directory over a file there":   {true, func(t *testing.T, src, dst string) { os.MkdirAll(dst, 0o755); writeFile(t, dst+"/d", "old", 0o600) }, "not a directory"},
		"a directory over a file here":    {false, func(t *testing.T, src, dst string) { os.MkdirAll(dst, 0o755); writeFile(t, dst+"/d", "old", 0o600) }, "is not a directory"},
		"a file over a directory there":   {true, func(t *testing.T, src, dst string) { os.MkdirAll(dst+"/d/f07/x", 0o755) }, "is a directory"},
		"a file over a directory here":    {false, func(t *testing.T, src, dst string) { os.MkdirAll(dst+"/d/f07/x", 0o755) }, "file exists"},
		"where nothing may be made there": {true, func(t *testing.T, src, dst string) { os.MkdirAll(dst+"/d", 0o755); os.Chmod(dst+"/d", 0o555) }, "permission denied"},
		"where nothing may be made here":  {false, func(t *testing.T, src, dst string) { os.MkdirAll(dst+"/d", 0o755); os.Chmod(dst+"/d", 0o555) }, "permission denied"},
		"a link to a directory here":      {false, func(t *testing.T, src, dst string) { os.MkdirAll(dst, 0o755); os.Symlink("/etc", dst+"/d") }, "is not a directory"},
	} {
		t.Run(name, func(t *testing.T) {
			var errs [2]string
			for i := range errs {
				b := startGuestBox(t, i == 0)
				here, there := t.TempDir(), filepath.Join(b.root, "t")
				src, dst := filepath.Join(here, "t"), there
				args := []string{"-r", src + "/", "sb1:/t"}
				if !tc.up {
					src, dst = dst, src
					args = []string{"-r", "sb1:/t/", here + "/t"}
				}
				tree(t, src)
				tc.prep(t, src, dst)
				t.Cleanup(func() { makeWritable(here); makeWritable(b.root) })
				err := cmdCp(args)
				if err == nil {
					t.Fatal("no error")
				}
				errs[i] = strings.ReplaceAll(strings.ReplaceAll(err.Error(), here, "HERE"), b.root, "ROOT")
				if i == 0 {
					continue // the last requests may still be at work there
				}
				makeWritable(dst)
				os.MkdirAll(dst, 0o755)
				for p, what := range treeIn(t, dst) {
					var n int
					base := filepath.Base(p)
					if strings.HasPrefix(base, ".safepit-") {
						t.Errorf("left %s", p)
					}
					if _, err := fmt.Sscanf(base, "f%02d", &n); err == nil && what[0] == '-' && !strings.HasSuffix(what, fmt.Sprintf(" %q", fmt.Sprint("new ", n))) {
						t.Errorf("%s is %s", p, what)
					}
				}
			}
			// Side by side, any of the files may be the first to fail; and a
			// temporary file has a name of its own.
			which := regexp.MustCompile(`f\d\d`)
			for i := range errs {
				errs[i] = which.ReplaceAllString(errs[i], "fNN")
				if a, _, ok := strings.Cut(errs[i], ".safepit-cp-"); ok {
					errs[i] = a + errs[i][strings.LastIndex(errs[i], ":"):]
				}
			}
			if errs[0] != errs[1] || !strings.Contains(errs[1], tc.want) {
				t.Errorf("%q, file by file %q, want %q", errs[1], errs[0], tc.want)
			}
		})
	}
}

// 1,000 small files take a few requests, large ones one each.
func TestCpRequestsForManyFiles(t *testing.T) {
	b := startGuestBox(t, false)
	b.far = true // else a download has no reason to wait for more files
	src := t.TempDir()
	for i := range 1000 {
		d := filepath.Join(src, fmt.Sprintf("d%02d", i%100))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(d, fmt.Sprint(i)), strings.Repeat("x", 2000), 0o644)
	}
	for i := range 3 {
		writeFile(t, filepath.Join(src, fmt.Sprint("large", i)), strings.Repeat("x", proto.ArchiveFileSize+1), 0o644)
	}
	if err := cmdCp([]string{"-r", src + "/", "sb1:/t"}); err != nil {
		t.Fatal(err)
	}
	// Where to, whether it takes archives, 4 of them, and the large files.
	if n := b.requests.Load(); n > 9 {
		t.Errorf("upload: %d requests", n)
	}
	b.requests.Store(0)
	out := filepath.Join(t.TempDir(), "out")
	if err := cmdCp([]string{"-r", "sb1:/t/", out}); err != nil {
		t.Fatal(err)
	}
	// How many files come together depends on this machine: about 10 requests, and
	// always less than one for each directory.
	if n := b.requests.Load(); n > 60 {
		t.Errorf("download: %d requests", n)
	}
	sameTree(t, "the copy of the copy", treeIn(t, out), treeIn(t, src))
}

// Gateways of two versions behind one address, or a sandbox that was replaced:
// what an archive was refused goes file by file.
func TestCpWithoutArchivesAfterAll(t *testing.T) {
	b := startGuestBox(t, false)
	src := t.TempDir()
	for i := range 50 {
		writeFile(t, filepath.Join(src, fmt.Sprint(i)), fmt.Sprint("data ", i), 0o644)
	}
	c := testClient(t)
	up := &treeUpload{cpRequests: newCpRequests(t.Context(), c), c: c, id: "sb1"}
	up.probe(t.Context())
	if !up.packs.Load() {
		t.Fatal("it takes no archives")
	}
	b.old.Store(true)
	for i := range 50 {
		up.add(upFile{filepath.Join(src, fmt.Sprint(i)), fmt.Sprint("/t/", i), 7, 0o644})
	}
	up.flush()
	if err := up.wait(); err != nil {
		t.Fatal(err)
	}
	if b.archives.Load() != 2 {
		t.Errorf("%d archives", b.archives.Load())
	}
	sameTree(t, "upload", treeIn(t, filepath.Join(b.root, "t")), treeIn(t, src))
}

// No tar is larger than what a proxy takes that nobody told otherwise.
func TestCpArchiveFitsAProxy(t *testing.T) {
	src := t.TempDir()
	for i := range 700 {
		writeFile(t, filepath.Join(src, fmt.Sprintf("é%d%s", i, strings.Repeat("n", i%150))), strings.Repeat("x", i%2), 0o644)
	}
	for i := range 9 {
		writeFile(t, filepath.Join(src, fmt.Sprint(i)), strings.Repeat("x", proto.ArchiveFileSize-1023), 0o644)
	}
	s := countCp(t)
	s.files.archives = true
	var archives atomic.Int64
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if isArchive(r) {
			archives.Add(1)
			if r.ContentLength > 1<<20 {
				t.Errorf("%d bytes", r.ContentLength)
			}
		}
		return true
	}
	if err := cmdCp([]string{"-r", src + "/", "sb1:/dst"}); err != nil {
		t.Fatal(err)
	}
	if n := len(s.files.find("/dst").entries); n != 709 || archives.Load() < 4 {
		t.Errorf("%d files, %d archives", n, archives.Load())
	}
}

// A file that grew after it was looked at goes by itself.
func TestCpFileThatGrows(t *testing.T) {
	b := startGuestBox(t, false)
	src := t.TempDir()
	c := testClient(t)
	up := &treeUpload{cpRequests: newCpRequests(t.Context(), c), c: c, id: "sb1"}
	up.packs.Store(true)
	for i, size := range []int{1, proto.ArchiveFileSize + 1, 1} {
		p := filepath.Join(src, fmt.Sprint(i))
		writeFile(t, p, strings.Repeat("x", size), 0o644)
		up.add(upFile{p, fmt.Sprint("/t/", i), 1, 0o644})
	}
	up.flush()
	if err := up.wait(); err != nil {
		t.Fatal(err)
	}
	if b.requests.Load() != 2 {
		t.Errorf("%d requests, want 2", b.requests.Load())
	}
	sameTree(t, "upload", treeIn(t, filepath.Join(b.root, "t")), treeIn(t, src))
}

// The archive comes from the sandbox. Whatever is in it, only the files of the
// listing are written, with what was sent for them, or the copy fails.
func TestCpHostileArchives(t *testing.T) {
	const n = 5
	type entry struct {
		tar.Header
		data string
	}
	file := func(name, data string) entry {
		return entry{tar.Header{Name: name, Mode: 0o4777, Size: int64(len(data))}, data}
	}
	good := func(from, to int) (out []entry) {
		for i := from; i < to; i++ {
			out = append(out, file(fmt.Sprintf("/src/d/f%d", i), fmt.Sprint("data ", i)))
		}
		return out
	}
	var pax bytes.Buffer // of a file with a long name, without what is after its first two blocks
	tar.NewWriter(&pax).WriteHeader(&tar.Header{Name: strings.Repeat("é", 1000), Mode: 0o644})
	header := pax.Bytes()[:pax.Len()-512]
	with := func(bad ...entry) []entry { return slices.Concat(good(0, 2), bad, good(2, n)) }
	for name, tc := range map[string]struct {
		entries []entry
		raw     func([]byte) []byte
		ok      bool
	}{
		"as asked":               {good(0, n), nil, true},
		"more than asked":        {append(good(0, n), file("/src/d/more", "x"), file("../../more", "x")), nil, true},
		"above the target":       {with(file("../../escape", "x")), nil, false},
		"above, by a known name": {with(file("/src/d/../../../escape", "x")), nil, false},
		"an absolute name":       {with(file("/tmp/escape", "x")), nil, false},
		"a file twice":           {with(file("/src/d/f1", "again")), nil, false},
		"in another order":       {slices.Concat(good(1, n), good(0, 1)), nil, false},
		"another case":           {[]entry{file("/src/d/F0", "x")}, nil, false},
		"a link in the place of a file": {append([]entry{{tar.Header{Name: "/src/d/f0", Typeflag: tar.TypeSymlink, Linkname: "/etc"}, ""}},
			file("/src/d/f0/passwd", "x")), nil, false},
		"a hard link":          {[]entry{{tar.Header{Name: "/src/d/f0", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"}, ""}}, nil, false},
		"a directory":          {[]entry{{tar.Header{Name: "/src/d/f0/", Typeflag: tar.TypeDir}, ""}}, nil, false},
		"a device":             {[]entry{{tar.Header{Name: "/src/d/f0", Typeflag: tar.TypeBlock}, ""}}, nil, false},
		"a pipe":               {[]entry{{tar.Header{Name: "/src/d/f0", Typeflag: tar.TypeFifo}, ""}}, nil, false},
		"too large":            {[]entry{file("/src/d/f0", strings.Repeat("x", proto.ArchiveFileSize+1))}, nil, false},
		"a size of a petabyte": {[]entry{{tar.Header{Name: "/src/d/f0", Size: 1 << 50}, ""}}, nil, false},
		"cut in a file":        {good(0, n), func(b []byte) []byte { return b[:1024+512+3] }, false},
		"not a tar":            {nil, func([]byte) []byte { return bytes.Repeat([]byte("hello "), 200) }, false},
		"headers without end":  {nil, func([]byte) []byte { return bytes.Repeat(header, 2000) }, false},
		"nothing":              {nil, func([]byte) []byte { return nil }, true}, // then each is asked for by itself
		"ends early":           {good(0, 2), nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			var body bytes.Buffer
			tw := tar.NewWriter(&body)
			for _, e := range tc.entries {
				if err := tw.WriteHeader(&e.Header); err != nil {
					t.Fatal(err)
				}
				io.WriteString(tw, e.data)
			}
			tw.Close() // fails where the contents aren't there
			raw := body.Bytes()
			if tc.raw != nil {
				raw = tc.raw(raw)
			}
			d := &cpNode{name: "d", dir: true, mode: "drwxr-xr-x"}
			for i := range n {
				d.entries = append(d.entries, &cpNode{name: fmt.Sprint("f", i), mode: "-rw-r-----", data: fmt.Sprint("data ", i)})
			}
			s := countCp(t, d)
			s.files.archives = true
			var asked atomic.Bool
			s.before = func(w http.ResponseWriter, r *http.Request) bool {
				if !isArchive(r) || asked.Swap(true) {
					return true
				}
				w.Write(raw)
				return false
			}
			base := t.TempDir()
			out := filepath.Join(base, "x", "out")
			if err := os.Mkdir(filepath.Dir(out), 0o755); err != nil {
				t.Fatal(err)
			}
			err := cmdCp([]string{"-r", "sb1:/src", out})
			if (err == nil) != tc.ok {
				t.Errorf("error %v", err)
			}
			if !asked.Load() {
				t.Error("no archive was asked for")
			}
			got := treeIn(t, base)
			for i := range n {
				p := fmt.Sprintf("x/out/d/f%d", i)
				if what, ok := got[p]; (ok || tc.ok) && what != fmt.Sprintf("-rw-r----- %q", fmt.Sprint("data ", i)) {
					t.Errorf("%s is %q", p, what)
				}
				delete(got, p)
			}
			for _, p := range []string{".", "x", "x/out", "x/out/d"} {
				delete(got, p)
			}
			if len(got) != 0 {
				t.Errorf("also there: %q", got)
			}
		})
	}
}

// A connection that is cut in an archive ends the copy with an error, wherever
// that is, also between two files.
func TestCpArchiveThatIsCut(t *testing.T) {
	whole := func() []*cpNode {
		d := &cpNode{name: "d", dir: true, mode: "drwxr-xr-x"}
		for i := range 5 {
			d.entries = append(d.entries, &cpNode{name: fmt.Sprint("f", i), mode: "-rw-r--r--", data: strings.Repeat("x", 512)})
		}
		return []*cpNode{d}
	}
	for _, at := range []int{0, 512, 700, 1024, 2048, 5 * 1024, 5*1024 + 512} {
		s := countCp(t, whole()...)
		s.files.archives = true
		s.before = func(w http.ResponseWriter, r *http.Request) bool {
			if !isArchive(r) {
				return true
			}
			rec := httptest.NewRecorder()
			s.files.ServeHTTP(rec, r)
			w.Write(rec.Body.Bytes()[:at])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		out := filepath.Join(t.TempDir(), "out")
		if err := cmdCp([]string{"-r", "sb1:/src", out}); err == nil || !strings.HasPrefix(err.Error(), "cannot reach server at ") {
			t.Errorf("cut after %d bytes: %v", at, err)
		}
		if left := temporary(out); len(left) != 0 {
			t.Errorf("cut after %d bytes: left %v", at, left)
		}
	}

	// Up: the answer doesn't come, or says that less arrived than was sent.
	src := t.TempDir()
	for i := range 5 {
		writeFile(t, filepath.Join(src, fmt.Sprint(i)), "x", 0o644)
	}
	for name, answer := range map[string]func(http.ResponseWriter){
		"cut":   func(http.ResponseWriter) { panic(http.ErrAbortHandler) },
		"fewer": func(w http.ResponseWriter) { io.WriteString(w, `{"files":4}`) },
		"none":  func(w http.ResponseWriter) { io.WriteString(w, `{}`) },
	} {
		s := countCp(t)
		s.files.archives = true
		s.before = func(w http.ResponseWriter, r *http.Request) bool {
			if isArchive(r) && r.ContentLength > 1024 { // not the probe
				io.Copy(io.Discard, r.Body)
				answer(w)
				return false
			}
			return true
		}
		if err := cmdCp([]string{"-r", src + "/", "sb1:/dst"}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// A flush waits for the files that are being written from memory, also for one
// that fails, and so all of them share it.
func TestDiskFlushIsForAllThatAreComing(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := newDiskFlush(info)
	coming := make([]*comingFile, 40)
	for i := range coming {
		coming[i] = d.expect()
	}
	var wg sync.WaitGroup
	for i, c := range coming {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer c.done()
			if i == 7 {
				return
			}
			f, err := os.Create(filepath.Join(dir, fmt.Sprint(i)))
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			if err := d.sync(f, c); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if d.coming != 0 || runtime.GOOS == "darwin" && (d.begun != 1 || d.ended != 1) {
		t.Errorf("%d flushes, and %d files still to come", d.begun, d.coming)
	}
}

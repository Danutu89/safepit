//go:build linux || darwin

package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
)

// cpNode is a file or directory of the pretended sandbox.
type cpNode struct {
	name    string
	mode    string // as listed
	dir     bool
	data    string
	entries []*cpNode
	fault   byte // how the server answers for this node; 0 = well
}

// cpFake serves the file API from a tree. The listings say what the tree
// says, twice the same name included; reads by path find the first match.
type cpFake struct {
	mu       sync.Mutex
	root     *cpNode
	faulted  bool // a broken answer was sent
	archives bool // knows them, and trees; else it is an old server
}

func (s *cpFake) find(p string) *cpNode {
	n := s.root
next:
	for _, part := range strings.Split(strings.Trim(path.Clean("/"+p), "/"), "/") {
		if part == "" {
			continue
		}
		for _, e := range n.entries {
			if e.name == part {
				n = e
				continue next
			}
		}
		return nil
	}
	return n
}

func (s *cpFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	if isArchive(r) {
		switch {
		case !s.archives:
			http.NotFound(w, r)
		case r.Method == http.MethodPut:
			s.putArchive(w, r)
		default:
			s.readArchive(w, r)
		}
		return
	}
	p := r.URL.Query().Get("path")
	if r.Method == http.MethodPut {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		m, _ := strconv.ParseUint(r.URL.Query().Get("mode"), 8, 32)
		s.put(path.Clean("/"+p), string(b), os.FileMode(m))
		io.WriteString(w, "{}")
		return
	}
	n := s.find(p)
	if n == nil {
		fail(404, "no such file or directory")
		return
	}
	list := strings.HasSuffix(r.URL.Path, "/files/list")
	switch {
	case list && !n.dir:
		fail(500, "not a directory")
		return
	case !list && n.dir:
		fail(400, "is a directory")
		return
	}
	body := []byte(n.data)
	if list {
		body, _ = json.Marshal(s.list(p, n, s.archives && r.URL.Query().Get("tree") == "1"))
	}
	if n.fault != 0 {
		s.faulted = true
	}
	switch n.fault {
	case 1:
		fail(500, "broken")
	case 2: // cut
		w.Header().Set("Content-Length", strconv.Itoa(len(body)+10))
		w.Write(body)
	case 3: // cut without a length
		w.Write(body)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	default:
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Write(body)
	}
}

func (s *cpFake) list(p string, n *cpNode, tree bool) []proto.TreeEntry {
	out := []proto.TreeEntry{}
	for _, e := range n.entries {
		l := proto.TreeEntry{FileEntry: proto.FileEntry{Name: e.name, Mode: e.mode, IsDir: e.dir, Size: int64(len(e.data))}}
		if below := s.find(path.Join(p, e.name)); tree && e.dir && utf8.ValidString(e.name) && below != nil && below.dir && below.fault == 0 {
			if below != n && !strings.HasPrefix(p, path.Join(p, e.name)) { // not "." or ".."
				l.Entries = s.list(path.Join(p, e.name), below, true)
			}
		}
		out = append(out, l)
	}
	return out
}

func (s *cpFake) readArchive(w http.ResponseWriter, r *http.Request) {
	var req proto.ArchiveRequest
	json.NewDecoder(r.Body).Decode(&req)
	tw := tar.NewWriter(w)
	for _, p := range req.Paths {
		n := s.find(p)
		if n == nil || n.dir || n.fault == 1 {
			break
		}
		tw.WriteHeader(&tar.Header{Name: p, Mode: 0o644, Size: int64(len(n.data))})
		if n.fault != 0 { // cut before the contents, or in the middle of them
			s.faulted = true
			io.WriteString(tw, n.data[:len(n.data)/2])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		io.WriteString(tw, n.data)
	}
	tw.Close()
}

func (s *cpFake) putArchive(w http.ResponseWriter, r *http.Request) {
	tr := tar.NewReader(r.Body)
	for n := 0; ; n++ {
		h, err := tr.Next()
		if err != nil {
			json.NewEncoder(w).Encode(proto.ArchiveWritten{Files: n})
			return
		}
		b, _ := io.ReadAll(tr)
		s.put(path.Clean("/"+h.Name), string(b), os.FileMode(h.Mode))
	}
}

func (s *cpFake) put(p, data string, mode os.FileMode) {
	n := s.root
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for i, part := range parts {
		var next *cpNode
		for _, e := range n.entries {
			if e.name == part {
				next = e
			}
		}
		if next == nil {
			next = &cpNode{name: part, dir: i < len(parts)-1, mode: "drwxr-xr-x"}
			n.entries = append(n.entries, next)
		}
		n = next
	}
	n.data, n.mode = data, mode.String()
}

// cpServer is one HTTP server for all the inputs of a fuzz process.
type cpServer struct {
	mu  sync.Mutex
	cur *cpFake
}

func (s *cpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cur := s.cur
	s.mu.Unlock()
	cur.ServeHTTP(w, r)
}

func startCpServer(f *testing.F) (use func(*cpFake)) {
	f.Helper()
	s := &cpServer{}
	srv := httptest.NewServer(s)
	f.Cleanup(srv.Close)
	home := f.TempDir()
	f.Setenv("HOME", home)
	f.Setenv("XDG_CONFIG_HOME", home)
	f.Setenv("SAFEPIT_URL", srv.URL)
	f.Setenv("SAFEPIT_API_KEY", "sp_k")
	oldIn, oldOut, oldErr := cliIn, cliOut, cliErr
	f.Cleanup(func() { cliIn, cliOut, cliErr = oldIn, oldOut, oldErr })
	cliOut, cliErr = io.Discard, io.Discard
	return func(c *cpFake) {
		s.mu.Lock()
		s.cur = c
		s.mu.Unlock()
	}
}

func (r *fuzzInput) text(max byte) string {
	n := min(int(r.next()%(max+1)), len(r.b))
	s := string(r.b[:n])
	r.b = r.b[n:]
	return s
}

var (
	cpNames = []string{
		"a", "b", "d", "link", "flink", "A", "D", "..", ".", "", "/etc", "../outside/kept", "..\\x", "a/b", "a\x00", "-r", "con:x",
		"\u00e9", "e\u0301", "\u00df", "ss", "\u212a", "k", "name with space", "new\nline", "\x1b[31m", ".safepit-cp-0", strings.Repeat("n", 255), strings.Repeat("n", 256), "~", "$HOME", "*",
	}
	cpModes = []string{
		"-rw-r--r--", "-rwxr-xr-x", "----------", "-r--------", "-rwxrwxrwx", "", "-", "Lrwxrwxrwx", "Srwxr-xr-x", "prw-r--r--",
		"Dcrw-rw-rw-", "urwxr-xr-x", "-rw-r--r--x", "drwxr-xr-x", "d---------", "drwxrwxrwt", "dr-xr-xr-x", "?", "ugtrwxrwxrwx",
	}
)

func (r *fuzzInput) name() string {
	if n := int(r.next()); n < len(cpNames)*6 {
		return strings.ToValidUTF8(cpNames[n%len(cpNames)], "\ufffd")
	}
	return strings.ToValidUTF8(r.text(12), "\ufffd")
}

func (r *fuzzInput) tree(depth int, count *int) []*cpNode {
	var out []*cpNode
	for n := r.next() % 5; n > 0 && *count < 40; n-- {
		*count++
		e := &cpNode{name: r.name(), mode: cpModes[int(r.next())%len(cpModes)]}
		kind := r.next()
		if kind >= 250 {
			e.fault = 1 + kind%3
		}
		if e.dir = kind%3 == 0 && depth < 5; e.dir {
			e.entries = r.tree(depth+1, count)
		} else {
			e.data = fmt.Sprintf("<%d>%s", *count, r.text(20))
		}
		out = append(out, e)
	}
	return out
}

// tooDeep reports that only the length of the whole path keeps p from being
// opened. cp goes one directory at a time and can make such directories; see
// TestCpDownloadBeyondTheLongestPath. A single name that is too long is not
// excused.
func tooDeep(p string) bool {
	_, err := os.Lstat(p)
	return errors.Is(err, syscall.ENAMETOOLONG) && len(p) >= 1024 && len(filepath.Base(p)) <= 255
}

// openTree makes every directory under dir readable and returns the modes the
// directories had.
func openTree(t *testing.T, dir string) map[string]os.FileMode {
	t.Helper()
	modes := map[string]os.FileMode{}
	var open func(string)
	open = func(d string) {
		st, err := os.Lstat(d)
		if err != nil {
			t.Fatal(err)
		}
		modes[d] = st.Mode().Perm()
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
		list, err := os.ReadDir(d)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range list {
			if p := filepath.Join(d, e.Name()); e.IsDir() && !tooDeep(p) {
				open(p)
			}
		}
	}
	open(dir)
	return modes
}

// dirMode is the mode openTree found for p. A disk that ignores case may know
// the directory by another name: "D" copied into an existing "d".
func dirMode(t *testing.T, modes map[string]os.FileMode, p string) os.FileMode {
	t.Helper()
	if mode, ok := modes[p]; ok {
		return mode
	}
	want, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	for d, mode := range modes {
		if st, err := os.Lstat(d); err == nil && os.SameFile(st, want) {
			return mode
		}
	}
	t.Fatalf("%q is not a directory", p)
	return 0
}

// readWithMode reads a file whatever its mode, and returns the mode too.
func readWithMode(t *testing.T, p string) (string, os.FileMode) {
	t.Helper()
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() {
		t.Fatalf("%q is not a file: %v %v", p, st, err)
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, st.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	return string(b), st.Mode().Perm()
}

// Whatever tree a sandbox lists: nothing outside the destination changes, a
// good file is replaced only by a whole one, no temporary file stays, and
// exit 0 means that every file of the listing is there.
func FuzzCpTreeDownload(f *testing.F) {
	use := startCpServer(f)
	f.Add([]byte{}, false)
	for _, s := range [][]byte{
		{4, 0, 0, 1, 2, 'h', 'i', 2, 13, 0, 2, 1, 0, 1, 0, 3, 0, 1, 0, 4, 0, 1, 0}, // a, d/{b,..}, link
		{2, 0, 0, 1, 0, 5, 0, 1, 0},                                   // a and A
		{2, 17, 0, 1, 0, 18, 0, 1, 0},                                 // é in both forms
		{2, 1, 0, 1, 0, 1, 0, 1, 0},                                   // b twice
		{2, 2, 13, 0, 1, 1, 0, 1, 0, 6, 13, 0, 1, 1, 0, 1, 0},         // d/b and D/b
		{1, 11, 0, 1, 0},                                              // ../outside/kept
		{2, 3, 13, 0, 1, 1, 0, 1, 0, 1, 0, 1, 0},                      // link/b through the symlink
		{1, 4, 0, 1, 0},                                               // the file symlink
		{2, 0, 0, 250, 3, 'a', 'b', 'c', 1, 0, 1, 0},                  // a broken read of a
		{1, 2, 14, 0, 1, 1, 2, 1, 0},                                  // a directory without permissions
		{1, 200, 0, 1, 0}, {1, 8, 0, 1, 0}, {1, 7, 13, 0, 1, 1, 0, 1}, // raw name, ".", ".." as a directory
	} {
		f.Add(s, true)
		f.Add(s, false)
	}
	f.Add([]byte("0{000{000{000{"), false) // beyond the longest path of macOS
	check := func(t *testing.T, in []byte, existing, archives bool) error {
		count := 0
		r := &fuzzInput{in}
		fake := &cpFake{archives: archives, root: &cpNode{dir: true, entries: []*cpNode{{name: "src", dir: true, mode: "drwxr-xr-x", entries: r.tree(0, &count)}}}}
		use(fake)

		base := t.TempDir()
		outside, out := filepath.Join(base, "outside"), filepath.Join(base, "out")
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(os.Mkdir(outside, 0o755))
		must(os.WriteFile(filepath.Join(outside, "kept"), []byte("outside"), 0o640))
		old := map[string]bool{}
		if existing {
			must(os.Mkdir(out, 0o755))
			must(os.Mkdir(filepath.Join(out, "d"), 0o755))
			for _, n := range []string{"a", "b", "d/b"} {
				must(os.WriteFile(filepath.Join(out, n), []byte("old "+n), 0o600))
				old["old "+n] = true
			}
			must(os.Symlink(outside, filepath.Join(out, "link")))
			must(os.Symlink(filepath.Join(outside, "kept"), filepath.Join(out, "flink")))
		}
		cpErr := cmdCp([]string{"-r", "safepit:/src/", out})
		if fake.faulted && cpErr == nil {
			t.Fatal("exit 0 after a broken answer")
		}

		list, err := os.ReadDir(outside)
		must(err)
		if data, mode := readWithMode(t, filepath.Join(outside, "kept")); len(list) != 1 || data != "outside" || mode != 0o640 {
			t.Fatalf("outside the destination: %v, %q, %v", list, data, mode)
		}
		if list, _ := os.ReadDir(base); len(list) > 2 {
			t.Fatalf("next to the destination: %v", list)
		}
		if _, err := os.Lstat(out); err != nil {
			if cpErr == nil {
				t.Fatal("exit 0 without the destination")
			}
			return cpErr
		}
		dirModes := openTree(t, out)

		sent := map[string]bool{}
		listed := map[string]bool{}
		var walk func(rel string, n *cpNode)
		walk = func(rel string, n *cpNode) {
			for _, e := range n.entries {
				listed[e.name] = true
				if !e.dir {
					sent[e.data] = true
				}
				if strings.HasPrefix(e.mode, "L") || (!e.dir && e.mode != "" && e.mode[0] != '-') {
					continue
				}
				p := filepath.Join(rel, e.name)
				if e.dir {
					walk(p, e)
				}
				if cpErr != nil || tooDeep(p) {
					continue
				}
				if e.dir {
					if got := dirMode(t, dirModes, p); got != modeOr(e.mode, 0o755) {
						t.Fatalf("directory %q has mode %v, listed as %q", p, got, e.mode)
					}
				} else if data, mode := readWithMode(t, p); data != e.data || mode != modeOr(e.mode, 0o644) {
					t.Fatalf("exit 0, but %q holds %q (%v), not %q (%q)", p, data, mode, e.data, e.mode)
				}
			}
		}
		walk(out, fake.root.entries[0])
		must(filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if strings.HasPrefix(d.Name(), ".safepit-cp-") && !listed[d.Name()] {
				t.Fatalf("temporary file left: %q", p)
			}
			if tooDeep(p) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.Type().IsRegular() {
				if data, _ := readWithMode(t, p); !old[data] && !sent[data] {
					t.Fatalf("%q holds %q: neither the old file nor a sent one", p, data)
				}
			}
			return nil
		}))
		return cpErr
	}
	f.Fuzz(func(t *testing.T, in []byte, existing bool) {
		old := check(t, in, existing, false)
		if packed := check(t, in, existing, true); (packed == nil) != (old == nil) {
			t.Fatalf("with archives: %v; file by file: %v", packed, old)
		}
	})
}

// A file deeper than the longest path the system takes arrives whole, or cp
// fails and leaves no piece of it.
func TestCpDownloadBeyondTheLongestPath(t *testing.T) {
	srv := &cpServer{}
	hs := httptest.NewServer(srv)
	defer hs.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("SAFEPIT_URL", hs.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")

	name := strings.Repeat("n", 200)
	const depth = 25 // 5000 bytes; Linux takes 4096, macOS 1024
	node := &cpNode{name: "f", mode: "-rw-r--r--", data: "deep"}
	for range depth {
		node = &cpNode{name: name, mode: "drwxr-xr-x", dir: true, entries: []*cpNode{node}}
	}
	srv.cur = &cpFake{root: &cpNode{dir: true, entries: []*cpNode{{name: "src", dir: true, mode: "drwxr-xr-x", entries: []*cpNode{node}}}}}
	out := filepath.Join(t.TempDir(), "out")
	cpErr := cmdCp([]string{"-r", "safepit:/src/", out})

	root, err := os.OpenRoot(out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { root.Close() }()
	for i := range depth {
		next, err := root.OpenRoot(name)
		if err != nil {
			t.Fatalf("directory %d: %v (cp: %.100v)", i+1, err, cpErr)
		}
		root.Close()
		root = next
	}
	list, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		t.Fatal(err)
	}
	if cpErr != nil {
		if len(list) != 0 {
			t.Fatalf("cp failed and left %v", list)
		}
		return
	}
	if b, err := fs.ReadFile(root.FS(), "f"); err != nil || string(b) != "deep" || len(list) != 1 {
		t.Fatalf("exit 0, but the last directory has %v; f: %q, %v", list, b, err)
	}
}

// What is copied into a sandbox and back is the same: names, bytes, modes.
func FuzzCpRoundTrip(f *testing.F) {
	use := startCpServer(f)
	f.Add([]byte{}, []byte(""))
	f.Add([]byte{3, 0, 0, 1, 2, 'h', 'i', 2, 13, 0, 2, 1, 0, 1, 0, 23, 1, 1, 0}, []byte("one\x00two\xff\r\n"))
	f.Add([]byte{4, 24, 0, 1, 0, 25, 3, 1, 0, 15, 4, 1, 0, 30, 1, 1, 0}, []byte("\xef\xbb\xbfbom"))
	f.Add([]byte{2, 12, 0, 1, 0, 28, 0, 1, 0}, bytes.Repeat([]byte("x"), 70000))
	f.Fuzz(func(t *testing.T, in, data []byte) {
		fake := &cpFake{root: &cpNode{dir: true}, archives: len(data)%2 == 0} // or an old server
		use(fake)
		base := t.TempDir()
		src := filepath.Join(base, "src")
		if err := os.Mkdir(src, 0o755); err != nil {
			t.Fatal(err)
		}
		count := 0
		r := &fuzzInput{in}
		// Names that the disk refuses are left out; the rest is read back, as
		// two names may be one file here.
		var build func(dir string, list []*cpNode)
		build = func(dir string, list []*cpNode) {
			for _, e := range list {
				p := filepath.Join(dir, e.name)
				if filepath.Dir(p) != dir || e.name == "" {
					continue
				}
				if e.dir {
					if os.Mkdir(p, 0o755) == nil {
						build(p, e.entries)
					}
				} else if f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
					f.WriteString(e.data)
					f.Chmod(parseModeString(e.mode) | 0o400) // as listed, but readable
					f.Close()
				}
			}
		}
		build(src, r.tree(0, &count))
		one := filepath.Join(src, "one")
		os.Remove(one)
		if os.WriteFile(one, data, 0o640) != nil {
			t.Skip("a directory has the name")
		}
		want, unsafe := map[string]string{}, false
		add := func(m map[string]string, root string) {
			if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				rel, _ := filepath.Rel(root, p)
				unsafe = unsafe || strings.Contains(rel, `\`) // refused on the way back
				b, mode := readWithMode(t, p)
				m[rel] = fmt.Sprintf("%v %q", mode, b)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		add(want, src)
		cp := func(args ...string) error { return cmdCp(append([]string{"-r"}, args...)) }
		if err := cp(src, "safepit:/up"); err != nil {
			t.Fatalf("upload: %v", err)
		}
		err := cp("safepit:/up", filepath.Join(base, "back"))
		if unsafe {
			if err == nil {
				t.Fatal("a name with a backslash was downloaded")
			}
			return
		}
		if err != nil {
			t.Fatalf("download: %v", err)
		}
		got := map[string]string{}
		add(got, filepath.Join(base, "back"))
		if len(got) != len(want) {
			t.Fatalf("got %d files, want %d: %v, %v", len(got), len(want), got, want)
		}
		for name, w := range want {
			if got[name] != w {
				t.Fatalf("%q came back as %.200s, want %.200s", name, got[name], w)
			}
		}

		cliIn = bytes.NewReader(data)
		if err := cmdCp([]string{"-", "safepit:/in/stdin"}); err != nil {
			t.Fatalf("from stdin: %v", err)
		}
		var stdout bytes.Buffer
		cliOut = &stdout
		err = cmdCp([]string{"safepit:/in/stdin", "-"})
		cliOut = io.Discard
		if err != nil || !bytes.Equal(stdout.Bytes(), data) {
			t.Fatalf("through stdin and stdout: %d bytes of %d, %v", stdout.Len(), len(data), err)
		}
	})
}

// The side of a copy that is in a sandbox is never taken for a local path or
// the other way round, and nothing of the argument is lost.
func FuzzCpSide(f *testing.F) {
	for _, s := range []string{"-", "", "a", "sbabc:/x", "sbabc:x", "sbabc:", "C:/x", "C:\\x", "./a:/b", "a b:/x", ":/x", "abc:/x", "abc:x", "sb1:-", "sb1:/a:b", "x.y:/z", "SB1:x"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		side, err := parseCPSide(s)
		if err != nil {
			if !strings.HasPrefix(s, "sb") || !strings.HasSuffix(s, ":") {
				t.Fatalf("%q refused: %v", s, err)
			}
			return
		}
		if side.remote {
			if side.id+":"+side.remotePath != s || side.id == "" || side.remotePath == "" || strings.ContainsAny(side.id, ":/") || side.local != "" {
				t.Fatalf("%q read as %+v", s, side)
			}
			return
		}
		if side.local != s || side.id != "" || side.remotePath != "" {
			t.Fatalf("%q read as %+v", s, side)
		}
		if id, p, ok := strings.Cut(s, ":"); ok && cpRemoteIDPattern.MatchString(id) && p != "" {
			t.Fatalf("%q taken for a local path", s)
		}
	})
}

// Modes survive the way through the listing, whatever is before them.
func FuzzCpMode(f *testing.F) {
	f.Add(uint32(0o755), "")
	f.Add(uint32(0o4711), "x")
	f.Add(uint32(0xffffffff), "-rw")
	f.Fuzz(func(t *testing.T, m uint32, raw string) {
		mode := os.FileMode(m)
		if got := parseModeString(mode.String()); got != mode.Perm() {
			t.Fatalf("%v came back as %v", mode, got)
		}
		if got := parseModeString(raw); got&^0o777 != 0 {
			t.Fatalf("%q gives %v", raw, got)
		}
	})
}

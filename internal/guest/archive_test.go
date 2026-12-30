//go:build unix

package guest

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	"github.com/Danutu89/safepit/internal/proto"
)

type entry struct {
	name       string
	mode       int64
	data, link string
	kind       byte
}

func tarOf(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: e.mode, Size: int64(len(e.data)), Linkname: e.link, Typeflag: e.kind}); err != nil {
			t.Fatal(err)
		}
		io.WriteString(tw, e.data)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// treeOf is all that is under root: names, modes, contents, links.
func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case info.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = fmt.Sprintf("%v %q", info.Mode(), b)
		case info.Mode()&os.ModeSymlink != 0:
			to, _ := os.Readlink(p)
			out[rel] = "-> " + to
		default:
			out[rel] = info.Mode().String()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// An archive writes what a PUT of each file writes, and fails like the one that
// fails; those before it stay. Two sandboxes start the same, one gets each.
func TestWriteArchiveIsManyWrites(t *testing.T) {
	long := strings.Repeat("d/", 60) + strings.Repeat("n", 200)
	for name, files := range map[string][]entry{
		"names": {{name: "/w/a b", mode: 0o644, data: "1"}, {name: "/w/a\nb", mode: 0o600, data: "2"}, {name: "/w/é", mode: 0o755, data: "3"},
			{name: "/w/ ", mode: 0o644, data: "4"}, {name: "/w/" + long, mode: 0o644, data: "5"}, {name: "relative/x", mode: 0o644, data: "6"}},
		"empty, and without a mode":  {{name: "/w/e", mode: 0o644}, {name: "/w/m", data: "x"}, {name: "/old/exec", data: "new"}},
		"out of the root":            {{name: "/../../../w/a", mode: 0o644, data: "1"}, {name: "../../b", mode: 0o644, data: "2"}},
		"the same twice":             {{name: "/w/a", mode: 0o600, data: "first"}, {name: "/w/a", mode: 0o644, data: "second"}},
		"through links":              {{name: "/old/link", mode: 0o644, data: "1"}, {name: "/old/dangling", mode: 0o644, data: "2"}, {name: "/old/dirlink/f", mode: 0o644, data: "3"}},
		"over a directory":           {{name: "/w/a", mode: 0o644, data: "1"}, {name: "/old/dir", mode: 0o644, data: "2"}, {name: "/w/c", mode: 0o644, data: "3"}},
		"below a file":               {{name: "/w/a", mode: 0o644, data: "1"}, {name: "/old/exec/f", mode: 0o644, data: "2"}, {name: "/w/c", mode: 0o644, data: "3"}},
		"over a pipe":                {{name: "/old/pipe", mode: 0o644, data: "1"}},
		"where it may not":           {{name: "/w/a", mode: 0o644, data: "1"}, {name: "/old/ro/f", mode: 0o644, data: "2"}},
		"below a link to nothing":    {{name: "/old/dangling/f", mode: 0o644, data: "1"}},
		"a name that is too long":    {{name: "/w/a", mode: 0o644, data: "1"}, {name: "/w/" + strings.Repeat("n", 300), mode: 0o644, data: "2"}},
		"a name that isn't UTF-8":    {{name: "/w/\xff\xfe", mode: 0o644, data: "1"}},
		"the root":                   {{name: "/w/..", mode: 0o644}},
		"setuid, which PUT can't be": {{name: "/w/a", mode: 0o4755, data: "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			var trees [2]map[string]string
			var answers [2]string
			for i := range trees {
				s, _ := newTestGuest(t)
				old := filepath.Join(s.cfg.Root, "old")
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				must(os.MkdirAll(filepath.Join(old, "dir"), 0o755))
				must(os.WriteFile(filepath.Join(old, "exec"), []byte("old"), 0o755))
				must(os.Chmod(filepath.Join(old, "exec"), 0o755))
				must(os.Symlink("exec", filepath.Join(old, "link")))
				must(os.Symlink("nothing", filepath.Join(old, "dangling")))
				must(os.Symlink("dir", filepath.Join(old, "dirlink")))
				must(syscall.Mkfifo(filepath.Join(old, "pipe"), 0o600))
				must(os.Mkdir(filepath.Join(old, "ro"), 0o555))
				if i == 0 {
					for _, f := range files {
						q := "?path=" + queryEscape(f.name)
						if m := f.mode & 0o777; m != 0 {
							q += fmt.Sprintf("&mode=%o", m)
						}
						if rec := ask(s, "PUT", "/v1/files"+q, strings.NewReader(f.data)); rec.Code != http.StatusOK {
							answers[i] = fmt.Sprint(rec.Code, rec.Body)
							break
						}
					}
				} else if rec := ask(s, "PUT", "/v1/files/archive", bytes.NewReader(tarOf(t, files...))); rec.Code != http.StatusOK {
					answers[i] = fmt.Sprint(rec.Code, rec.Body)
				} else if want := fmt.Sprintf(`{"files":%d}`, len(files)); strings.TrimSpace(rec.Body.String()) != want {
					t.Errorf("%s, want %s", rec.Body, want)
				}
				trees[i] = treeOf(t, s.cfg.Root)
			}
			if answers[0] != answers[1] {
				t.Errorf("one by one: %q\nas one:     %q", answers[0], answers[1])
			}
			for p := range trees[0] {
				if trees[0][p] != trees[1][p] {
					t.Errorf("%q: one by one %.100s, as one %.100s", p, trees[0][p], trees[1][p])
				}
			}
			if len(trees[0]) != len(trees[1]) {
				t.Errorf("%d entries one by one, %d as one", len(trees[0]), len(trees[1]))
			}
		})
	}
}

func queryEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// What isn't a regular file, or more than the file API takes, isn't written.
func TestWriteArchiveRefuses(t *testing.T) {
	file := entry{name: "/w/first", mode: 0o644, data: "1"}
	good := tarOf(t, file, entry{name: "/w/second", mode: 0o644, data: strings.Repeat("2", 5000)})
	// A sparse file has a size that takes nothing in the archive.
	var sparse bytes.Buffer
	tw := tar.NewWriter(&sparse)
	if err := tw.WriteHeader(&tar.Header{Name: "/w/sparse", Mode: 0o644, Size: 513, PAXRecords: map[string]string{
		"XXX.sparse.major": "1", "XXX.sparse.minor": "0", "XXX.sparse.name": "/w/sparse", "XXX.sparse.realsize": "1099511627776"}}); err != nil {
		t.Fatal(err)
	}
	tw.Write(append([]byte("1\n0\n1\n"), make([]byte, 507)...))
	tw.Close()
	for name, tc := range map[string]struct {
		body io.Reader
		code int
		want string
		left []string
	}{
		"a link and a file through it": {bytes.NewReader(tarOf(t, file, entry{name: "/w/l", kind: tar.TypeSymlink, link: "/etc"}, entry{name: "/w/l/f", data: "x"})),
			400, "is not a regular file", []string{"first"}},
		"a hard link":                      {bytes.NewReader(tarOf(t, entry{name: "/w/l", kind: tar.TypeLink, link: "/w/first"})), 400, "is not a regular file", nil},
		"a directory":                      {bytes.NewReader(tarOf(t, entry{name: "/w/d/", kind: tar.TypeDir, mode: 0o755})), 400, "is not a regular file", nil},
		"a device":                         {bytes.NewReader(tarOf(t, entry{name: "/w/n", kind: tar.TypeChar})), 400, "is not a regular file", nil},
		"no archive":                       {strings.NewReader(strings.Repeat("hello ", 200)), 400, "not a tar archive", nil},
		"cut in a file":                    {bytes.NewReader(good[:len(good)-4096]), 400, "unexpected EOF", []string{"first"}},
		"cut in a header":                  {bytes.NewReader(good[:1024+100]), 400, "unexpected EOF", []string{"first"}},
		"the connection broke between two": {io.MultiReader(bytes.NewReader(good[:1024]), iotest.ErrReader(io.ErrUnexpectedEOF)), 400, "unexpected EOF", []string{"first"}},
		"over 64 MiB": {io.MultiReader(bytes.NewReader(good[:1024]), bytes.NewReader(header(t, "/w/big", maxFileSize-100)), io.LimitReader(zeros{}, maxFileSize)),
			413, "64 MiB", []string{"first"}},
		"a sparse file":           {bytes.NewReader(bytes.ReplaceAll(sparse.Bytes(), []byte("XXX."), []byte("GNU."))), 413, "64 MiB", nil},
		"a size that isn't there": {bytes.NewReader(header(t, "/w/huge", 1<<50)), 413, "64 MiB", nil},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestGuest(t)
			rec := ask(s, "PUT", "/v1/files/archive", tc.body)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("%d %s, want %d %q", rec.Code, rec.Body, tc.code, tc.want)
			}
			var left []string
			list, _ := os.ReadDir(filepath.Join(s.cfg.Root, "w"))
			for _, e := range list {
				left = append(left, e.Name())
			}
			if !slices.Equal(left, tc.left) {
				t.Errorf("left %q, want %q", left, tc.left)
			}
		})
	}
}

// header is that of a file whose contents don't follow.
func header(t *testing.T, name string, size int64) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := tar.NewWriter(&b).WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: size}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The archive has the files as GET gives them, in the order asked for, and ends
// before the first that GET has to answer for.
func TestReadArchive(t *testing.T) {
	s, _ := newTestGuest(t)
	write := func(name, data string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(s.cfg.Root, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(data), 0o600), os.Chmod(p, mode)); err != nil {
			t.Fatal(err)
		}
	}
	long := "/r/" + strings.Repeat("d/", 60) + strings.Repeat("n", 200)
	most := strings.Repeat("m", proto.ArchiveFileSize)
	good := map[string]string{"/r/a b\n": "1", "/r/é": "", long: "long", "/r/most": most, "/r/x": "2"}
	for name, data := range good {
		write(name, data, 0o640)
	}
	write("/r/large", most+"m", 0o644)
	write("/r/secret", "x", 0)
	if err := errors.Join(syscall.Mkfifo(filepath.Join(s.cfg.Root, "r/pipe"), 0o600), os.Symlink("x", filepath.Join(s.cfg.Root, "r/link"))); err != nil {
		t.Fatal(err)
	}
	read := func(paths ...string) (names []string) {
		t.Helper()
		body, _ := json.Marshal(proto.ArchiveRequest{Paths: paths})
		rec := ask(s, "POST", "/v1/files/archive", bytes.NewReader(body))
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		tr := tar.NewReader(rec.Body)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				return names
			}
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(tr)
			if data, ok := good[h.Name]; ok && (string(b) != data || h.Mode != 0o640) || h.Typeflag != tar.TypeReg {
				t.Errorf("%q: %d bytes, mode %o", h.Name, len(b), h.Mode)
			}
			names = append(names, h.Name)
		}
	}
	all := []string{"/r/x", long, "/r/é", "/r/a b\n", "/r/most", "/r/x", "/r/link"}
	if got := read(all...); !slices.Equal(got, all) {
		t.Errorf("got %q", got)
	}
	bad := []string{"/r/none", "/r/large", "/r/pipe", "/r", ""}
	if os.Getuid() != 0 {
		bad = append(bad, "/r/secret")
	}
	for _, p := range bad {
		if got := read("/r/x", p, "/r/x"); !slices.Equal(got, []string{"/r/x"}) {
			t.Errorf("with %q: %q", p, got)
		}
	}
}

// A listing with ?tree=1 says of each directory all that is in it, or leaves it
// to a request of its own.
func TestListTree(t *testing.T) {
	s, _ := newTestGuest(t)
	list := func(q string) (out []proto.TreeEntry) {
		t.Helper()
		rec := ask(s, "GET", "/v1/files/list?path="+q, nil)
		if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("%d %.200s %v", rec.Code, rec.Body, err)
		}
		return out
	}
	root := filepath.Join(s.cfg.Root, "l")
	for _, d := range []string{"a/b/c", "empty", "closed", "wide"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"a/f", "a/b/c/f", "closed/f", "top"} {
		if err := os.WriteFile(filepath.Join(root, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Symlink("a", filepath.Join(root, "link")), os.Chmod(filepath.Join(root, "closed"), 0)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(root, "closed"), 0o755) })
	odd := os.Mkdir(filepath.Join(root, "\xff"), 0o755) == nil // not on every disk

	var walk func(in []proto.TreeEntry, at string) (unlisted []string)
	walk = func(in []proto.TreeEntry, at string) (unlisted []string) {
		alone := list(queryEscape(at))
		if len(alone) != len(in) {
			t.Fatalf("%s: %d entries, by itself %d", at, len(in), len(alone))
		}
		for i, e := range in {
			if e.FileEntry != alone[i].FileEntry || alone[i].Entries != nil {
				t.Errorf("%s: %+v, by itself %+v", at, e, alone[i])
			}
			switch {
			case e.Entries != nil:
				unlisted = append(unlisted, walk(e.Entries, at+"/"+e.Name)...)
			case e.IsDir:
				unlisted = append(unlisted, e.Name)
			}
		}
		return unlisted
	}
	var want []string
	if os.Getuid() != 0 {
		want = append(want, "closed")
	}
	if odd {
		want = append(want, "\ufffd")
	}
	if got := walk(list("/l&tree=1"), "/l"); !slices.Equal(got, want) {
		t.Errorf("not listed: %q, want %q", got, want)
	}

	// A directory that doesn't fit is left out whole.
	for i := range maxBelow {
		f, err := os.Create(filepath.Join(root, "wide", fmt.Sprint(i)))
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	if got := walk(list("/l&tree=1"), "/l"); !slices.Contains(got, "wide") {
		t.Errorf("not listed: %q", got)
	}
	if got := len(list("/l/wide&tree=1")); got != maxBelow {
		t.Errorf("by itself: %d entries", got)
	}
}

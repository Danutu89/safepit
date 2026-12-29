//go:build linux || darwin

package main

import (
	"errors"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Danutu89/safepit/internal/client"
)

// leftIn is what a copy left in dir, by name.
func leftIn(t *testing.T, dir string) []string {
	t.Helper()
	names := []string{}
	err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if rel, _ := filepath.Rel(dir, p); rel != "." {
			names = append(names, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// Where a directory of the sandbox lands: under its name in one that exists,
// as the copy itself when there is none, and without a name when the path has
// none to give or asks for the contents.
func TestCpTreeLandsWhereItSays(t *testing.T) {
	fakeFiles(t, map[string]fakeFile{"/w": {mode: "drwxr-xr-x"}, "/w/f": {mode: "-rw-r--r--", data: "x"}})
	for _, tc := range []struct {
		src, dst, want string
	}{
		{"sb1:/w", "", "w/f"},
		{"sb1:/w/", "", "f"},
		{"sb1:/w/..", "", "w/f"}, // the contents of /
		{"sb1:/", "", "w/f"},
		{"sb1:/w", "new", "new/f"},
	} {
		dir := t.TempDir()
		if err := cmdCp([]string{"-r", tc.src, filepath.Join(dir, tc.dst)}); err != nil {
			t.Errorf("%s: %v", tc.src, err)
			continue
		}
		if b, err := os.ReadFile(filepath.Join(dir, tc.want)); err != nil || string(b) != "x" {
			t.Errorf("%s to %q: %v, %q", tc.src, tc.dst, leftIn(t, dir), b)
		}
	}
}

// With -r a file is still a file.
func TestCpRecursiveOfAFile(t *testing.T) {
	fakeFiles(t, map[string]fakeFile{"/f": {mode: "-rwx------", data: "x"}})
	dir := t.TempDir()
	if err := cmdCp([]string{"-r", "sb1:/f", dir}); err != nil {
		t.Fatal(err)
	}
	if got := leftIn(t, dir); !slices.Equal(got, []string{"f"}) {
		t.Fatalf("left %v", got)
	}
	wantMode(t, filepath.Join(dir, "f"), 0o700)
	if err := cmdCp([]string{"-r", "sb1:/none", dir}); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("one that is not there: %v", err)
	}
}

// Of a tree only files and directories are copied: a link or a device of the
// sandbox is not made here.
func TestCpTreeSkipsWhatIsNotAFile(t *testing.T) {
	fakeFiles(t, map[string]fakeFile{
		"/w": {mode: "drwxr-xr-x"}, "/w/f": {mode: "-rw-r--r--", data: "x"}, "/w/link": {mode: "Lrwxrwxrwx", data: "secret"},
		"/w/dev": {mode: "Dcrw-rw-rw-", data: "zero"}, "/w/pipe": {mode: "prw-r--r--", data: "y"},
	})
	dst := filepath.Join(t.TempDir(), "out")
	if err := cmdCp([]string{"-r", "sb1:/w", dst}); err != nil {
		t.Fatal(err)
	}
	if got := leftIn(t, dst); !slices.Equal(got, []string{"f"}) {
		t.Errorf("left %v", got)
	}
}

// A copy that is refused says why, and leaves what is here as it was, with no
// half of a file beside it.
func TestCpDownloadsThatAreRefused(t *testing.T) {
	files := map[string]fakeFile{
		"/w": {mode: "drwxr-xr-x"}, "/w/f": {mode: "-rw-r--r--", data: "new"}, "/w/f\\g": {mode: "-rw-r--r--"},
		"/t": {mode: "drwxr-xr-x"}, "/t/d": {mode: "drwxr-xr-x"}, "/t/d/x": {mode: "-rw-r--r--", data: "new"},
		"/u": {mode: "drwxr-xr-x"}, "/u/x": {mode: "-rw-r--r--", data: "new"},
	}
	for name, tc := range map[string]struct {
		here map[string]string // a name with / at the end is a directory
		args []string          // the last one is under the directory of the test
		want string
	}{
		"a directory without -r":                {nil, []string{"sb1:/w", "f"}, "use -r"},
		"a directory to stdout":                 {nil, []string{"-r", "sb1:/w", "-"}, "cannot copy a directory to stdout"},
		"a tree over a file":                    {map[string]string{"f": "old"}, []string{"-r", "sb1:/t", "f"}, "exists and is not a directory"},
		"a tree under a file":                   {map[string]string{"f": "old"}, []string{"-r", "sb1:/t", "f/g"}, "not a directory"},
		"a file under a file":                   {map[string]string{"f": "old"}, []string{"sb1:/w/f", "f/g"}, "not a directory"},
		"a name with a separator of another OS": {map[string]string{"d/": ""}, []string{"sb1:/w/f\\g", "d"}, "as a file name"},
		"a tree with a name like that":          {map[string]string{"d/": ""}, []string{"-r", "sb1:/w/f\\g/", "d"}, "as a file name"},
		"a directory over a file":               {map[string]string{"t/d": "old"}, []string{"-r", "sb1:/t", "."}, "destination path d is not a directory"},
		"a file over a directory":               {map[string]string{"u/x/": ""}, []string{"-r", "sb1:/u", "."}, "x"},
	} {
		fakeFiles(t, files)
		dir := t.TempDir()
		for f, data := range tc.here {
			if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(f+"x")), 0o755); err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(f, "/") {
				writeFile(t, filepath.Join(dir, f), data, 0o600)
			}
		}
		before := leftIn(t, dir)
		args := slices.Clone(tc.args)
		if last := len(args) - 1; args[last] != "-" {
			args[last] = filepath.Join(dir, args[last])
		}
		if err := cmdCp(args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
		if after := leftIn(t, dir); !slices.Equal(before, after) {
			t.Errorf("%s: was %v, is %v", name, before, after)
		}
		for f, data := range tc.here {
			if b, _ := os.ReadFile(filepath.Join(dir, f)); string(b) != data {
				t.Errorf("%s: %s is now %q", name, f, b)
			}
		}
	}
}

// An error in the middle of a tree ends the copy with it.
func TestCpTreeThatBreaksInTheMiddle(t *testing.T) {
	const list = "GET /v1/sandboxes/sb1/files/list"
	useServer(t, map[string]string{
		list:                               `200 [{"name":"f","mode":"-rw-r--r--"}]`,
		"GET /v1/sandboxes/sb1/files":      `500 {"error":"the disk is gone"}`,
		"GET /v1/sandboxes/sb3/files/list": `200 [{"name":"d","mode":"-rwxr-xr-x"}]`,
		"GET /v1/sandboxes/sb3/files":      `400 {"error":"d is a directory"}`,
	})
	dst := t.TempDir()
	if _, _, _, err := sp(t, "", "cp", "-r", "sb1:/w", dst); err == nil || !strings.Contains(err.Error(), "the disk is gone") {
		t.Errorf("a file: %v", err)
	}
	// A link to a directory which the listing shows as a file is left out.
	if _, _, _, err := sp(t, "", "cp", "-r", "sb3:/w", filepath.Join(dst, "linked")); err != nil || len(leftIn(t, filepath.Join(dst, "linked"))) != 0 {
		t.Errorf("a file that is a directory: %v", err)
	}
}

// What is sent has to be a file of a size the server takes. This is said
// before anything is sent.
func TestCpUploadsThatAreRefused(t *testing.T) {
	uploads := fakeFiles(t, map[string]fakeFile{"/w": {mode: "drwxr-xr-x"}})
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	if err := os.Mkdir(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(tree, "big")
	writeFile(t, big, "", 0o600)
	if err := os.Truncate(big, client.MaxFileSize+1); err != nil { // without blocks on the disk
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"a big file":            {[]string{big, "sb1:/big"}, "64 MiB"},
		"a tree with one":       {[]string{"-r", tree, "sb1:/w"}, "64 MiB"},
		"a device":              {[]string{os.DevNull, "sb1:/f"}, "is not a regular file"},
		"nothing":               {[]string{filepath.Join(dir, "none"), "sb1:/f"}, "no such file"},
		"a directory":           {[]string{tree, "sb1:/f"}, "use -r"},
		"stdin to a directory":  {[]string{"-", "sb1:/w"}, "give a file path"},
		"a directory not there": {[]string{writeTemp(t), "sb1:/none/"}, "does not exist in the sandbox"},
	} {
		if err := cmdCp(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	old := cliIn
	defer func() { cliIn = old }()
	f, err := os.Open(big)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for name, in := range map[string]io.Reader{"64 MiB": f, "stdin broke": iotest.ErrReader(errors.New("stdin broke"))} {
		cliIn = in
		if err := cmdCp([]string{"-", "sb1:/f"}); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("stdin: %v, want %q", err, name)
		}
	}
	if len(uploads) != 0 {
		t.Errorf("sent %v", slices.Collect(maps.Keys(uploads)))
	}
}

func writeTemp(t *testing.T) string {
	f := filepath.Join(t.TempDir(), "f")
	writeFile(t, f, "x", 0o600)
	return f
}

// A tree goes under its name in a directory that exists, else it becomes the
// path itself, also one that ends in / or is /. Sockets and links stay here.
func TestCpTreeUploadPaths(t *testing.T) {
	uploads := fakeFiles(t, map[string]fakeFile{"/w": {mode: "drwxr-xr-x"}})
	dir, err := os.MkdirTemp("", "cp") // t.TempDir may be too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(tree, "d", "f"), "x", 0o600)
	if err := os.Symlink("d/f", filepath.Join(tree, "link")); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(tree, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for _, tc := range []struct{ src, dst, want string }{
		{tree, "sb1:/w", "/w/tree/d/f"},
		{tree + "/", "sb1:/w", "/w/d/f"},
		{tree, "sb1:/new", "/new/d/f"},
		{tree, "sb1:/new/", "/new/d/f"},
		{tree + "/", "sb1:/", "/d/f"},
	} {
		clear(uploads)
		if err := cmdCp([]string{"-r", tc.src, tc.dst}); err != nil || !maps.Equal(uploads, map[string]string{tc.want: "x"}) {
			t.Errorf("%s to %s: %v, sent %v, want %s", tc.src, tc.dst, err, uploads, tc.want)
		}
	}
}

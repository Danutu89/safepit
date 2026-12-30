//go:build linux || darwin

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

type fakeFile struct {
	mode string
	data string
}

// fakeFiles serves the file API from a map of absolute paths. A mode starting
// with "d" is a directory.
func fakeFiles(t *testing.T, files map[string]fakeFile) (uploads map[string]string) {
	t.Helper()
	setupTestHome(t)
	uploads = map[string]string{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("path")
		fail := func(code int, msg string) {
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(map[string]string{"error": msg})
		}
		if isArchive(r) { // an old server
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPut {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploads[p] = string(b)
			mu.Unlock()
			io.WriteString(w, "{}")
			return
		}
		clean := path.Clean(p)
		f, ok := files[clean]
		isDir := clean == "/" || strings.HasPrefix(f.mode, "d")
		switch {
		case !ok && !isDir:
			fail(404, "no such file")
		case strings.HasSuffix(r.URL.Path, "/files/list"):
			if !isDir {
				fail(400, "not a directory")
				return
			}
			list := []map[string]any{}
			for name, e := range files {
				if path.Dir(name) == clean {
					list = append(list, map[string]any{"name": path.Base(name), "mode": e.mode, "is_dir": strings.HasPrefix(e.mode, "d"), "size": len(e.data)})
				}
			}
			json.NewEncoder(w).Encode(list)
		case isDir:
			fail(400, "is a directory")
		default:
			io.WriteString(w, f.data)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	captureCLI(t, nil)
	return uploads
}

func wantMode(t *testing.T, file string, want os.FileMode) {
	t.Helper()
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != want {
		t.Errorf("%s has mode %v, want %v", filepath.Base(file), st.Mode().Perm(), want)
	}
}

func TestCpDownloadModes(t *testing.T) {
	fakeFiles(t, map[string]fakeFile{
		"/link":       {"Lrwxrwxrwx", "linked"},
		"/private":    {"----------", "secret"},
		"/tree":       {"drwxr-xr-x", ""},
		"/tree/none":  {"----------", "secret"},
		"/tree/wonly": {"--w-------", "drop"},
		"/tree/run":   {"-rwxr-xr-x", "#!"},
		"/tree/odd":   {"", "unknown mode"},
	})
	dir := t.TempDir()
	// A symlink's own mode is always 0777: it says nothing about the file.
	if err := cmdCp([]string{"id:/link", filepath.Join(dir, "link")}); err != nil {
		t.Fatal(err)
	}
	wantMode(t, filepath.Join(dir, "link"), 0o644)
	// No permissions at all is a real mode, not a missing one.
	if err := cmdCp([]string{"id:/private", filepath.Join(dir, "private")}); err != nil {
		t.Fatal(err)
	}
	wantMode(t, filepath.Join(dir, "private"), 0)
	if err := cmdCp([]string{"-r", "id:/tree", filepath.Join(dir, "tree")}); err != nil {
		t.Fatal(err)
	}
	wantMode(t, filepath.Join(dir, "tree", "none"), 0)
	wantMode(t, filepath.Join(dir, "tree", "wonly"), 0o200)
	wantMode(t, filepath.Join(dir, "tree", "run"), 0o755)
	wantMode(t, filepath.Join(dir, "tree", "odd"), 0o644)
}

// Copying onto a pipe or a device writes into it. Replacing it would, as root,
// turn /dev/null into a regular file.
func TestCpDownloadIntoPipeKeepsIt(t *testing.T) {
	fakeFiles(t, map[string]fakeFile{"/f": {"-rw-r--r--", "through the pipe"}})
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// Opened read-write so that neither side blocks on the other.
	r, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := cmdCp([]string{"id:/f", fifo}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(fifo)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("the pipe was replaced by %v", st.Mode())
	}
	buf := make([]byte, 64)
	n, err := r.Read(buf)
	if err != nil || string(buf[:n]) != "through the pipe" {
		t.Fatalf("read %q, %v", buf[:n], err)
	}
}

func TestCpTrailingSlashNeedsAnExistingDirectory(t *testing.T) {
	uploads := fakeFiles(t, map[string]fakeFile{"/f": {"-rw-r--r--", "x"}, "/dir": {"drwxr-xr-x", ""}})
	dir := t.TempDir()
	err := cmdCp([]string{"id:/f", filepath.Join(dir, "missing") + "/"})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("download: %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("download left %v behind", left)
	}
	local := filepath.Join(dir, "up")
	if err := os.WriteFile(local, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = cmdCp([]string{local, "id:/missing/"})
	if err == nil || !strings.Contains(err.Error(), "does not exist") || len(uploads) != 0 {
		t.Errorf("upload: %v, uploaded %v", err, uploads)
	}
	if err := cmdCp([]string{local, "id:/dir/"}); err != nil || uploads["/dir/up"] != "x" {
		t.Errorf("upload into a directory: %v, uploaded %v", err, uploads)
	}
}

// Names and messages come from the sandbox: they must not reach the terminal
// with their escape sequences.
func TestErrorsFromTheSandboxAreEscaped(t *testing.T) {
	const evil = "x\x1b]0;owned\x07"
	fakeFiles(t, map[string]fakeFile{
		"/tree":         {"drwxr-xr-x", ""},
		"/tree/" + evil: {"-rw-r--r--", "new"},
	})
	dst := t.TempDir()
	// The rename onto a non-empty directory fails with the name in the error.
	if err := os.MkdirAll(filepath.Join(dst, evil, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := cmdCp([]string{"-r", "id:/tree/", dst})
	if err == nil || strings.ContainsAny(err.Error(), "\x1b\x07") {
		t.Errorf("cp error: %q", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := http.StatusInternalServerError
		if r.Method == http.MethodDelete {
			code = http.StatusNotFound
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": "bad \x1b[2J \u202eevil"})
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	if err := cmdLs(nil); err == nil || strings.ContainsAny(err.Error(), "\x1b\u202e") {
		t.Errorf("ls error: %q", err)
	}
	_, errBuf := captureCLI(t, nil)
	if err := cmdRm([]string{"abc"}); err == nil || strings.ContainsAny(errBuf.String(), "\x1b\u202e") {
		t.Errorf("rm: %v, stderr %q", err, errBuf.String())
	}
}

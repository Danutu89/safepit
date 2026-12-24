package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestParseCPSide(t *testing.T) {
	cases := []struct {
		in         string
		remote     bool
		id, rpath  string
		local      string
		shouldFail bool
	}{
		{"sb1:/a/b", true, "sb1", "/a/b", "", false},
		{"sb2kmxq7abcd:/rel", true, "sb2kmxq7abcd", "/rel", "", false},
		{"-", false, "", "", "-", false},
		{"/tmp/local", false, "", "", "/tmp/local", false},
		{"dir/file.txt", false, "", "", "dir/file.txt", false},
		{"a:b", false, "", "", "a:b", false},
		{"dir/with:colon", false, "", "", "dir/with:colon", false},
		{"sb1:", false, "", "", "", true},
	}
	for _, tc := range cases {
		got, err := parseCPSide(tc.in)
		if tc.shouldFail {
			if err == nil {
				t.Errorf("parseCPSide(%q): want error, got %+v", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseCPSide(%q): %v", tc.in, err)
			continue
		}
		if got.remote != tc.remote || got.id != tc.id || got.remotePath != tc.rpath || got.local != tc.local {
			t.Errorf("parseCPSide(%q) = %+v", tc.in, got)
		}
	}
}

func TestParseAndUploadModes(t *testing.T) {
	cases := []struct {
		in   string
		want os.FileMode
	}{
		{"-rwxr-xr-x", 0o755},
		{"-rw-r--r--", 0o644},
		{"drwx------", 0o700},
		{"-rwsr-xr-x", 0o755},
		{"-rwSr--r--", 0o644},
		{"-rw-r--r-T", 0o644},
		{"garbage", 0},
		{"", 0},
	}
	for _, tc := range cases {
		if got := parseModeString(tc.in); got != tc.want {
			t.Errorf("parseModeString(%q) = %#o, want %#o", tc.in, got, tc.want)
		}
	}
}

func TestRecursiveDownloadRejectsTraversalNames(t *testing.T) {
	names := []string{"..", ".", "../escape.txt", "a/../../escape.txt", "/escape.txt", `a\b`, "sub/evil", "ok/../evil", "bad\x00name"}
	for i, bad := range names {
		bad := bad
		t.Run(itoa(i), func(t *testing.T) {
			setupTestHome(t)
			t.Setenv("SAFEPIT_API_KEY", "sp_k")
			container := t.TempDir()
			outside := filepath.Join(container, "escape.txt")
			target := filepath.Join(container, "out")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/sandboxes/sb1/files/list":
					json.NewEncoder(w).Encode([]map[string]any{
						{"name": bad, "path": "/tree/" + bad, "size": 4, "mode": "-rw-r--r--", "is_dir": false},
					})
				case "/v1/sandboxes/sb1/files":
					w.Write([]byte("evil"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			t.Setenv("SAFEPIT_URL", srv.URL)
			_, errBuf := captureCLI(t, nil)
			err := cmdCp([]string{"-r", "sb1:/tree", target})
			if err == nil || !strings.Contains(err.Error(), "unsafe file name") {
				t.Fatalf("want unsafe file name error, got %v (stderr %q)", err, errBuf.String())
			}
			if _, statErr := os.Stat(outside); statErr == nil {
				t.Fatalf("file escaped destination: %s exists", outside)
			}
			filepath.Walk(container, func(p string, info os.FileInfo, werr error) error {
				if werr != nil || info.IsDir() {
					return nil
				}
				if !strings.HasPrefix(p, target+string(os.PathSeparator)) {
					t.Errorf("unexpected file outside destination: %s", p)
				}
				return nil
			})
		})
	}
}

func TestRecursiveDownloadPartialTreeStaysInsideDestination(t *testing.T) {
	setupTestHome(t)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	container := t.TempDir()
	target := filepath.Join(container, "out")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sandboxes/sb1/files/list":
			json.NewEncoder(w).Encode([]map[string]any{
				{"name": "ok.txt", "size": 5, "mode": "-rw-r--r--", "is_dir": false},
				{"name": "../escape.txt", "size": 4, "mode": "-rw-r--r--", "is_dir": false},
			})
		case "/v1/sandboxes/sb1/files":
			if r.URL.Query().Get("path") == "/tree/ok.txt" {
				w.Write([]byte("hello"))
				return
			}
			w.WriteHeader(404)
			w.Write([]byte(`{"error":"unexpected path"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	_, _ = captureCLI(t, nil)
	err := cmdCp([]string{"-r", "sb1:/tree", target})
	if err == nil || !strings.Contains(err.Error(), "unsafe file name") {
		t.Fatalf("want unsafe file name error, got %v", err)
	}
	got, err := os.ReadFile(filepath.Join(target, "ok.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("good file not downloaded: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(container, "escape.txt")); err == nil {
		t.Fatal("escape.txt was written outside destination")
	}
}

func TestRecursiveDownloadRefusesSymlinkDirectoryInDestination(t *testing.T) {
	setupTestHome(t)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	container := t.TempDir()
	outside := filepath.Join(container, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(container, "dst")
	target := filepath.Join(dst, "tree")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(target, "link")); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sandboxes/sb1/files/list" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("path") {
		case "/tree":
			json.NewEncoder(w).Encode([]map[string]any{
				{"name": "link", "size": 0, "mode": "drwxr-xr-x", "is_dir": true},
			})
		case "/tree/link":
			json.NewEncoder(w).Encode([]map[string]any{
				{"name": "pwn.txt", "size": 3, "mode": "-rw-r--r--", "is_dir": false},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	_, _ = captureCLI(t, nil)
	err := cmdCp([]string{"-r", "sb1:/tree", dst})
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("want refusal, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "pwn.txt")); statErr == nil {
		t.Fatal("file was written through a destination symlink")
	}
}

func TestUploadDirSkipsEmptyDirsAndSymlinks(t *testing.T) {
	setupTestHome(t)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	var mu sync.Mutex
	puts := map[string]string{}
	modes := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sp_k" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.URL.Path == "/v1/sandboxes/sb1/files" && r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			p := r.URL.Query().Get("path")
			mu.Lock()
			puts[p] = string(b)
			modes[p] = r.URL.Query().Get("mode")
			mu.Unlock()
			w.Write([]byte(`{"path":"` + p + `","size":` + itoa(len(b)) + `}`))
		case r.URL.Path == "/v1/sandboxes/sb1/files/list":
			// The destination does not exist yet.
			w.WriteHeader(404)
			w.Write([]byte(`{"error":"no such file or directory"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)

	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "bin.dat"), []byte{0, 1, 2, 255}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(src, "a.txt"), filepath.Join(src, "link.txt")); err != nil {
		t.Fatal(err)
	}

	_, errBuf := captureCLI(t, nil)
	if err := cmdCp([]string{"-r", src, "sb1:/tree"}); err != nil {
		t.Fatalf("upload: %v %q", err, errBuf.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(puts) != 3 {
		t.Fatalf("uploaded files: %v", puts)
	}
	if puts["/tree/a.txt"] != "alpha" || modes["/tree/a.txt"] != "644" {
		t.Fatalf("a.txt: %q mode %q", puts["/tree/a.txt"], modes["/tree/a.txt"])
	}
	if puts["/tree/sub/run.sh"] != "#!/bin/sh\n" || modes["/tree/sub/run.sh"] != "755" {
		t.Fatalf("run.sh: %q mode %q", puts["/tree/sub/run.sh"], modes["/tree/sub/run.sh"])
	}
	if puts["/tree/sub/bin.dat"] != string([]byte{0, 1, 2, 255}) || modes["/tree/sub/bin.dat"] != "600" {
		t.Fatalf("bin.dat: %v mode %q", []byte(puts["/tree/sub/bin.dat"]), modes["/tree/sub/bin.dat"])
	}
	if _, ok := puts["/tree/link.txt"]; ok {
		t.Fatal("symlink was uploaded")
	}

	// A local file over the 64 MiB limit is refused before any PUT.
	big := filepath.Join(t.TempDir(), "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(64<<20 + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	_, _ = captureCLI(t, nil)
	err = cmdCp([]string{big, "sb1:/big.bin"})
	if err == nil || !strings.Contains(err.Error(), "64 MiB") {
		t.Fatalf("want size error, got %v", err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

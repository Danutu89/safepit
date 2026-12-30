package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Whether the destination is a directory decides where the files land, so an
// answer that doesn't say must stop the copy: guessing "no" puts the tree's
// files over those of an existing directory.
func TestCpStopsWhenDestinationIsUnclear(t *testing.T) {
	answers := map[string]struct {
		status int
		body   string
		copies bool
	}{
		"directory":        {200, `[]`, true},
		"missing":          {404, `{"error":"stat /work: no such file or directory"}`, true},
		"file":             {500, `{"error":"readdirent /work: not a directory"}`, true},
		"file, 400":        {400, `{"error":"not a directory"}`, true},
		"server error":     {500, `{"error":"node is unreachable"}`, false},
		"bad gateway":      {502, `<html>bad gateway</html>`, false},
		"rate limited":     {429, `{"error":"slow down"}`, false},
		"no permission":    {403, `{"error":"permission denied"}`, false},
		"cut connection":   {0, ``, false},
		"answer cut":       {200, `[{"name":"a"`, false},
		"unrelated answer": {200, `<html>hello</html>`, false},
	}
	sources := map[string]func(t *testing.T) (args []string, in io.Reader){
		"tree": func(t *testing.T) ([]string, io.Reader) {
			dir := filepath.Join(t.TempDir(), "tree")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "f"), []byte("new"), 0o644); err != nil {
				t.Fatal(err)
			}
			return []string{"-r", dir, "sb1:/work"}, nil
		},
		"file": func(t *testing.T) ([]string, io.Reader) {
			f := filepath.Join(t.TempDir(), "f")
			if err := os.WriteFile(f, []byte("new"), 0o644); err != nil {
				t.Fatal(err)
			}
			return []string{f, "sb1:/work"}, nil
		},
		"stdin": func(t *testing.T) ([]string, io.Reader) {
			return []string{"-", "sb1:/work"}, strings.NewReader("new")
		},
	}
	for name, a := range answers {
		for kind, source := range sources {
			t.Run(name+"/"+kind, func(t *testing.T) {
				setupTestHome(t)
				var mu sync.Mutex
				var uploads []string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if isArchive(r) { // an old server
						http.NotFound(w, r)
						return
					}
					if r.Method == http.MethodPut {
						mu.Lock()
						uploads = append(uploads, r.URL.Query().Get("path"))
						mu.Unlock()
						io.WriteString(w, `{"path":"/x","size":3}`)
						return
					}
					if a.status == 0 {
						panic(http.ErrAbortHandler)
					}
					w.WriteHeader(a.status)
					io.WriteString(w, a.body)
				}))
				defer srv.Close()
				t.Setenv("SAFEPIT_URL", srv.URL)
				t.Setenv("SAFEPIT_API_KEY", "sp_k")
				args, in := source(t)
				captureCLI(t, in)
				err := cmdCp(args)
				mu.Lock()
				defer mu.Unlock()
				if a.copies {
					if name == "directory" && kind == "stdin" {
						if err == nil || len(uploads) != 0 {
							t.Fatalf("stdin onto a directory: error %v, uploads %q", err, uploads)
						}
						return
					}
					if err != nil || len(uploads) != 1 {
						t.Fatalf("error %v, uploads %q", err, uploads)
					}
					return
				}
				if err == nil || len(uploads) != 0 {
					t.Fatalf("copied without knowing where: error %v, uploads %q", err, uploads)
				}
			})
		}
	}
}

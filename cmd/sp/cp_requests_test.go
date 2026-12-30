//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// cpCounter serves a cpFake and counts what is under way. before, if set, runs
// ahead of each answer, without a lock; it returns false when it has answered.
type cpCounter struct {
	files  *cpFake
	before func(w http.ResponseWriter, r *http.Request) bool

	mu              sync.Mutex
	changed         *sync.Cond
	now, peak       int
	bytes, maxBytes int64
	asked           map[string]int // by method and path in the sandbox
}

func (s *cpCounter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.Contains(r.URL.Path, "/files") {
		return // wakeAhead, which goes beside the copy
	}
	if isArchive(r) && !s.files.archives {
		http.NotFound(w, r)
		return
	}
	size := max(r.ContentLength, 0)
	s.mu.Lock()
	s.asked[r.Method+" "+r.URL.Query().Get("path")]++
	s.now++
	s.bytes += size
	s.peak, s.maxBytes = max(s.peak, s.now), max(s.maxBytes, s.bytes)
	s.changed.Broadcast()
	s.mu.Unlock()
	answer := s.before == nil || s.before(w, r)
	// Before the answer, after which sp may already send the next one.
	s.mu.Lock()
	s.now--
	s.bytes -= size
	s.mu.Unlock()
	if answer {
		s.files.ServeHTTP(w, r)
	}
}

// waitPeak returns when n requests have been under way at once, and false when
// that takes far too long.
func (s *cpCounter) waitPeak(n int) bool {
	late := time.AfterFunc(20*time.Second, s.changed.Broadcast)
	defer late.Stop()
	end := time.Now().Add(20 * time.Second)
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.peak < n && time.Now().Before(end) {
		s.changed.Wait()
	}
	return s.peak >= n
}

func (s *cpCounter) requests() (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.asked {
		n += k
	}
	return n
}

// countCp points sp at a sandbox with entries in /src and an empty /dst.
func countCp(t *testing.T, entries ...*cpNode) *cpCounter {
	t.Helper()
	setupTestHome(t)
	s := &cpCounter{asked: map[string]int{}, files: &cpFake{root: &cpNode{dir: true, entries: []*cpNode{
		{name: "src", dir: true, mode: "drwxr-xr-x", entries: entries}, {name: "dst", dir: true, mode: "drwxr-xr-x"},
	}}}}
	s.changed = sync.NewCond(&s.mu)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	captureCLI(t, nil)
	return s
}

func isFile(r *http.Request) bool    { return strings.HasSuffix(r.URL.Path, "/files") }
func isArchive(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/files/archive") }

// manyDirs is a tree of n directories with one file each.
func manyDirs(n int) (entries []*cpNode) {
	for i := range n {
		entries = append(entries, &cpNode{name: fmt.Sprintf("d%02d", i), dir: true, mode: "drwxr-xr-x", entries: []*cpNode{
			{name: "f", mode: "-rw-r--r--", data: fmt.Sprint("data ", i)}}})
	}
	return entries
}

func localDirs(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for i := range n {
		d := filepath.Join(dir, fmt.Sprintf("d%02d", i))
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(d, "f"), fmt.Sprint("data ", i), 0o644)
	}
	return dir + "/"
}

// A copy of a tree has as many requests under way as the client is good for, in
// different directories too, and never more.
func TestCpRequestsGoSideBySide(t *testing.T) {
	const n = 40
	check := func(s *cpCounter, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if s.peak != client.DefaultParallel {
			t.Errorf("%d requests at once, want %d", s.peak, client.DefaultParallel)
		}
	}
	together := func(s *cpCounter) func(http.ResponseWriter, *http.Request) bool {
		return func(_ http.ResponseWriter, r *http.Request) bool {
			if isFile(r) && !s.waitPeak(client.DefaultParallel) {
				t.Error("the others didn't come")
			}
			return true
		}
	}

	down := countCp(t, manyDirs(n)...)
	down.before = together(down)
	out := filepath.Join(t.TempDir(), "out")
	check(down, cmdCp([]string{"-r", "sb1:/src", out}))
	for i := range n {
		if b, err := os.ReadFile(filepath.Join(out, fmt.Sprintf("d%02d", i), "f")); err != nil || string(b) != fmt.Sprint("data ", i) {
			t.Errorf("file %d: %q, %v", i, b, err)
		}
	}
	if got := len(leftIn(t, out)); got != 2*n {
		t.Errorf("%d entries, want %d", got, 2*n)
	}

	up := countCp(t)
	up.before = together(up)
	check(up, cmdCp([]string{"-r", localDirs(t, n), "sb1:/dst"}))
	for i := range n {
		if f := up.files.find(fmt.Sprintf("/dst/d%02d/f", i)); f == nil || f.data != fmt.Sprint("data ", i) {
			t.Errorf("file %d arrived as %v", i, f)
		}
	}
}

// Files on their way are in memory: together no more than the largest one.
func TestCpUploadBoundsWhatIsInMemory(t *testing.T) {
	const size = 24 << 20 // two fit, three don't
	dir := t.TempDir()
	for _, name := range []string{"a", "b", "c", "d"} {
		writeFile(t, filepath.Join(dir, name), "", 0o600)
		if err := os.Truncate(filepath.Join(dir, name), size); err != nil {
			t.Fatal(err)
		}
	}
	s := countCp(t)
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut {
			return true
		}
		if !s.waitPeak(2) {
			t.Error("the other one didn't come")
		}
		if n, _ := io.Copy(io.Discard, r.Body); n != size {
			t.Errorf("%d bytes came", n)
		}
		io.WriteString(w, "{}")
		return false
	}
	if err := cmdCp([]string{"-r", dir + "/", "sb1:/dst"}); err != nil {
		t.Fatal(err)
	}
	if s.peak != 2 || s.maxBytes != 2*size {
		t.Errorf("%d requests at once with %d bytes, want 2 with %d", s.peak, s.maxBytes, 2*size)
	}

	// The largest file there may be goes alone.
	r := &cpRequests{limit: client.DefaultParallel}
	r.changed = sync.NewCond(&r.mu)
	r.take(client.MaxFileSize)
	started := make(chan struct{})
	go func() {
		r.take(1)
		close(started)
	}()
	r.mu.Lock()
	if r.underway != 1 {
		t.Error("another one went beside the largest")
	}
	r.mu.Unlock()
	r.give(client.MaxFileSize)
	<-started
}

// The rate limit of the server slows a copy down. Side by side, requests use up
// the retries of the client that would do for one after the other.
func TestCpGoesOnAtTheRateLimit(t *testing.T) {
	const retries = client.DefaultMaxRetries + 1
	for name, tc := range map[string]struct {
		refused int // of the requests of each file
		wait    string
		slept   int
	}{
		"briefly": {retries, "0", 0},
		"long":    {retries, "90", 1}, // more than the client waits for
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			slept := 0
			old := cpSleep
			t.Cleanup(func() { cpSleep = old })
			cpSleep = func(_ context.Context, d time.Duration) error {
				if d != 90*time.Second {
					t.Errorf("waits %v", d)
				}
				mu.Lock()
				defer mu.Unlock()
				slept++
				return nil
			}
			limit := func(s *cpCounter) func(http.ResponseWriter, *http.Request) bool {
				return func(w http.ResponseWriter, r *http.Request) bool {
					if !isFile(r) {
						return true
					}
					s.mu.Lock()
					n := s.asked[r.Method+" "+r.URL.Query().Get("path")]
					s.mu.Unlock()
					mu.Lock()
					refuse := n <= tc.refused && tc.slept == 0 || slept < tc.slept
					mu.Unlock()
					if refuse {
						w.Header().Set("Retry-After", tc.wait)
						w.WriteHeader(http.StatusTooManyRequests)
						io.WriteString(w, `{"error":"rate limit exceeded for API key"}`)
					}
					return !refuse
				}
			}
			s := countCp(t, manyDirs(20)...)
			s.before = limit(s)
			out := filepath.Join(t.TempDir(), "out")
			if err := cmdCp([]string{"-r", "sb1:/src", out}); err != nil {
				t.Errorf("download: %v", err)
			}
			if got := len(leftIn(t, out)); got != 40 {
				t.Errorf("%d entries, want 40", got)
			}
			slept = 0
			s = countCp(t)
			s.before = limit(s)
			if err := cmdCp([]string{"-r", localDirs(t, 20), "sb1:/dst"}); err != nil {
				t.Errorf("upload: %v", err)
			}
			if got := len(s.files.find("/dst").entries); got != 20 {
				t.Errorf("%d directories arrived, want 20", got)
			}
		})
	}
}

// One that the rate limit refused goes alone.
func TestCpRequestAlone(t *testing.T) {
	r := &cpRequests{limit: 2}
	r.ctx, r.cancel = context.WithCancelCause(t.Context())
	other, refused, end := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go r.request(func(context.Context) error {
		close(other)
		<-refused
		close(end)
		return nil
	})
	<-other
	calls := 0
	if err := r.request(func(context.Context) error {
		if calls++; calls == 1 {
			close(refused)
			return &client.APIError{StatusCode: http.StatusTooManyRequests}
		}
		select {
		case <-end:
		default:
			t.Error("the other one is still under way")
		}
		if r.alone.TryRLock() {
			t.Error("another one may start")
		}
		return nil
	}); err != nil || calls != 2 {
		t.Errorf("%d calls: %v", calls, err)
	}
}

// The error is the one that ended the copy, not what it did to the others; and
// nothing is asked for after it. The last of the files that take all the places
// gets it, whichever that is; the others stay in the middle until sp hangs up.
func TestCpEndsWithTheFirstError(t *testing.T) {
	const places = client.DefaultParallel
	run := func(s *cpCounter, out string, args ...string) {
		t.Helper()
		var mu sync.Mutex
		files, atError := 0, 0
		late := make(chan struct{}) // closed when one comes after the error
		s.before = func(w http.ResponseWriter, r *http.Request) bool {
			if !isFile(r) {
				return true
			}
			io.Copy(io.Discard, r.Body)
			mu.Lock()
			files++
			n := files
			if n == places {
				atError = s.requests()
			}
			if n == places+1 {
				close(late)
			}
			mu.Unlock()
			switch {
			case n > places:
				return true
			case n < places:
				if out != "" { // half of a file, for a temporary one
					w.Header().Set("Content-Length", "10")
					io.WriteString(w, "half")
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-late:
				}
				return false
			}
			for end := time.Now().Add(20 * time.Second); out != "" && len(temporary(out)) < places-1; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Errorf("%d temporary files, want %d", len(temporary(out)), places-1)
					break
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"the disk is gone"}`)
			return false
		}
		if err := cmdCp(args); err == nil || err.Error() != "server error (HTTP 500): the disk is gone" {
			t.Errorf("the error is %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if n := s.requests(); n != atError {
			t.Errorf("%d requests after the error", n-atError)
		}
		if left := temporary(out); len(left) != 0 {
			t.Errorf("left: %v", left)
		}
	}
	out := filepath.Join(t.TempDir(), "out")
	run(countCp(t, manyDirs(40)...), out, "-r", "sb1:/src", out)
	run(countCp(t), "", "-r", localDirs(t, 40), "sb1:/dst")
}

// temporary are the files of a copy of manyDirs to out that are not in place yet.
func temporary(out string) []string {
	names, _ := filepath.Glob(filepath.Join(out, "*", ".safepit-cp-*"))
	return names
}

// Which of two names that are one file here is kept, and what is said, doesn't
// depend on which arrives first.
func TestCpNamesThatAreOneFile(t *testing.T) {
	if dir := t.TempDir(); os.WriteFile(filepath.Join(dir, "a"), nil, 0o600) == nil {
		if _, err := os.Stat(filepath.Join(dir, "A")); err != nil {
			t.Skip("this disk tells a from A")
		}
	}
	dir := func(name string) *cpNode {
		return &cpNode{name: name, dir: true, mode: "drwxr-xr-x", entries: []*cpNode{{name: "f", mode: "-rw-r--r--", data: name}}}
	}
	for want, entries := range map[string][]*cpNode{
		"/src/A and /src/a are one file": {{name: "A", mode: "-rw-r--r--", data: "first"}, {name: "a", mode: "-rw-r--r--", data: "second"}},
		"/src/D and /src/d are one file": {dir("D"), dir("d")},
		"/src/X and /src/x are one file": {{name: "X", mode: "-rw-r--r--", data: "first"}, dir("x")},
		"/src/Y and /src/y are one file": {dir("Y"), {name: "y", mode: "-rw-r--r--", data: "second"}},
	} {
		s := countCp(t, entries...)
		second := make(chan struct{})
		s.before = func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Query().Get("path") {
			case "/src/A":
				<-second
			case "/src/a":
				s.files.ServeHTTP(w, r)
				close(second)
				return false
			}
			return true
		}
		out := filepath.Join(t.TempDir(), "out")
		if err := cmdCp([]string{"-r", "sb1:/src", out}); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%v, want %s", err, want)
		}
		if strings.HasPrefix(want, "/src/A") {
			if b, _ := os.ReadFile(filepath.Join(out, "a")); string(b) != "first" || !slices.Equal(leftIn(t, out), []string{"A"}) {
				t.Errorf("left %q in %v", b, leftIn(t, out))
			}
		}
	}
}

// A directory that may not be written to gets that mode when all is in it.
func TestCpIntoReadOnlyDirectories(t *testing.T) {
	in := &cpNode{name: "in", dir: true, mode: "dr-x------"}
	ro := &cpNode{name: "ro", dir: true, mode: "dr-xr-xr-x", entries: []*cpNode{in}}
	for i := range 40 {
		f := &cpNode{name: fmt.Sprintf("f%02d", i), mode: "-r--r--r--", data: "x"}
		in.entries, ro.entries = append(in.entries, f), append(ro.entries, f)
	}
	countCp(t, ro)
	out := filepath.Join(t.TempDir(), "out")
	t.Cleanup(func() { os.Chmod(filepath.Join(out, "ro"), 0o755); os.Chmod(filepath.Join(out, "ro/in"), 0o755) })
	if err := cmdCp([]string{"-r", "sb1:/src", out}); err != nil {
		t.Fatal(err)
	}
	if got := len(leftIn(t, out)); got != 82 {
		t.Errorf("%d entries, want 82", got)
	}
	wantMode(t, filepath.Join(out, "ro"), 0o555)
	wantMode(t, filepath.Join(out, "ro/in"), 0o500)
	wantMode(t, filepath.Join(out, "ro/in/f39"), 0o444)
}

// A tree without an end is refused, 512 directories down. The first 500 are left
// out: each takes longer to open than the one above it.
func TestCpTreeThatIsTooDeep(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]proto.FileEntry{{Name: "d", IsDir: true, Mode: "drwxr-xr-x"}})
	}))
	defer srv.Close()
	c, err := client.New(client.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	d := newTreeDownload(newCpRequests(t.Context(), c), "", c, "sb1", root, nil)
	d.stop(d.dir("/src", "", nil, 500))
	if err := d.wait(); err == nil || err.Error() != "directory tree is too deep" {
		t.Error(err)
	}
	if n := len(leftIn(t, root.Name())); n != 13 {
		t.Errorf("%d directories, want 13", n)
	}
}

// A signal ends a download at once, as itself, and leaves no temporary file. Not
// Ctrl-C's: whoever runs the tests in the background may have it ignored.
func TestCpInterrupted(t *testing.T) {
	s := countCp(t, manyDirs(40)...)
	s.mu.Lock() // sp is another process here
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if isFile(r) { // half of a file
			w.Header().Set("Content-Length", "10")
			io.WriteString(w, "half")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return false
		}
		return true
	}
	s.mu.Unlock()
	out := filepath.Join(t.TempDir(), "out")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSafepitHelper$")
	cmd.Env = append(os.Environ(), "SAFEPIT_TEST_ARGS="+strings.Join([]string{"cp", "-r", "sb1:/src", out}, "\n"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); len(temporary(out)) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no temporary file came")
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Errorf("it ended with %v", err)
	}
	if left := temporary(out); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// Files that become durable side by side: a flush that fails is only the error of
// whoever began it.
func TestDiskFlush(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := newDiskFlush(info)
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := os.Create(filepath.Join(dir, fmt.Sprint(i)))
			if err != nil {
				t.Error(err)
				return
			}
			if err := d.sync(f, nil); err != nil {
				t.Error(err)
			}
			f.Close()
			if d.sync(f, nil) == nil {
				t.Error("no error for a closed file")
			}
		}()
	}
	wg.Wait()
	if runtime.GOOS == "darwin" && (d.begun < 1 || d.begun > 64 || d.ended != d.begun || d.running) {
		t.Errorf("%d flushes began and %d ended for 64 files", d.begun, d.ended)
	}
}

// Through ssh each connection may be a login, and sshd takes only so many at once.
func TestSSHClientTakesFewerRequests(t *testing.T) {
	shortHome(t)
	for persist, want := range map[string]int{"": 8, "0": 4} {
		t.Setenv(sshPersistEnv, persist)
		c, err := cliNewSSHClient("http://localhost:1", "sp_k", "me@vps")
		if err != nil {
			t.Fatal(err)
		}
		if c.Parallel() != want {
			t.Errorf("%s=%q: %d requests at once, want %d", sshPersistEnv, persist, c.Parallel(), want)
		}
	}
}

//go:build unix

package gateway

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/store"
)

// realGuest is a node with a real guest agent behind it. It counts what the
// guest answers with.
type realGuest struct {
	h     http.Handler
	work  string
	bytes atomic.Int64
	calls atomic.Int64
	// before, when set, sees each request first.
	before func(r *http.Request)
}

type countedAnswer struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c countedAnswer) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p))) // before the client can have them, and look at n
	return c.ResponseWriter.Write(p)
}

func (c countedAnswer) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (g *realGuest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, path, ok := strings.Cut(r.URL.Path, "/guest/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	r.URL.Path = "/" + path
	if g.before != nil {
		g.before(r)
	}
	g.calls.Add(1)
	g.h.ServeHTTP(countedAnswer{w, &g.bytes}, r)
}

func newRealGuest(t *testing.T) (*testServer, *realGuest) {
	t.Helper()
	root := t.TempDir()
	g := &realGuest{work: filepath.Join(root, "work")}
	if err := os.Mkdir(g.work, 0o755); err != nil {
		t.Fatal(err)
	}
	gs, err := guest.New(guest.Config{Root: "/", Workdir: g.work, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gs.Close() })
	g.h = gs.ControlHandler()
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(g)
	s.addSandbox("sb1", "a")
	return s, g
}

func (g *realGuest) write(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(g.work, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// job runs a command in the background, to its end.
func (g *realGuest) job(s *testServer, command string) (job int) {
	s.t.Helper()
	started, _ := s.tool("a", "/mcp/sb1", "exec", args(s.t, map[string]any{"command": command, "background": true}))
	if _, err := fmt.Sscanf(started, "started in the background as job %d;", &job); err != nil {
		s.t.Fatal(started, err)
	}
	s.tool("a", "/mcp/sb1", "job", args(s.t, map[string]any{"action": "wait", "job": job}))
	return job
}

func args(t testing.TB, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The regression guard for what a tool call moves out of a sandbox: an answer
// has at most mcpMaxText bytes, so the guest doesn't send a file or an output
// that is a thousand times as long. Bytes and requests, never time.
func TestMCPBytesFromTheGuest(t *testing.T) {
	s, g := newRealGuest(t)
	line := strings.Repeat("x", 99) + "\n"
	big := g.write(t, "big", []byte(strings.Repeat(line, 100_000)))
	small := g.write(t, "small", []byte(strings.Repeat("x", 1<<10)))
	job := g.job(s, "yes | head -c 2000000")
	for _, op := range []struct {
		name, tool string
		args       map[string]any
		bytes      int64
		calls      int64
	}{
		{"read_file of 10 MB", "read_file", map[string]any{"path": big}, 10_000, 1},
		{"read_file of its end", "read_file", map[string]any{"path": big, "offset": 99_991}, 1_000, 1},
		{"read_file of 1 KiB", "read_file", map[string]any{"path": small}, 1 << 10, 1},
		{"exec that prints 16 MB", "exec", map[string]any{"command": "yes " + line[:99] + " | head -c 16000000"}, 38_000, 1},
		{"job logs of 2 MB", "job", map[string]any{"action": "logs", "job": job}, 17_500, 3},
	} {
		b, c := g.bytes.Load(), g.calls.Load()
		if text, failed := s.tool("a", "/mcp/sb1", op.tool, args(t, op.args)); failed {
			t.Fatalf("%s: %.300s", op.name, text)
		}
		b, c = g.bytes.Load()-b, g.calls.Load()-c
		t.Logf("%-24s %9d bytes, %d requests", op.name, b, c)
		if b > op.bytes || c > op.calls {
			t.Errorf("%s takes %d bytes and %d requests of the guest, more than its budget of %d and %d", op.name, b, c, op.bytes, op.calls)
		}
	}
}

// older makes the guest one from before it could cut out what an answer shows:
// it doesn't know the headers that ask for that.
func (g *realGuest) older(yes bool) {
	g.before = nil
	if yes {
		g.before = func(r *http.Request) {
			r.Header.Del("X-Safepit-Window")
			r.Header.Del("X-Safepit-Log-Limit")
			r.Header.Del("X-Safepit-Keep-Output")
		}
	}
}

// same calls a tool with this guest and with an older one, which must answer
// the same.
func (g *realGuest) same(s *testServer, tool string, v map[string]any) string {
	s.t.Helper()
	g.older(true)
	want, wantFailed := s.tool("a", "/mcp/sb1", tool, args(s.t, v))
	g.older(false)
	got, failed := s.tool("a", "/mcp/sb1", tool, args(s.t, v))
	if got != want || failed != wantFailed {
		s.t.Errorf("%s %v differs from what an older guest gives:\n%v %.300q\n... %.300q\nwant\n%v %.300q\n... %.300q", tool, v,
			failed, got, got[max(0, len(got)-300):], wantFailed, want, want[max(0, len(want)-300):])
	}
	return got
}

// anyText is a text of about size bytes: lines of every length, with what is
// hard to cut.
func anyText(r *rand.Rand, size int) []byte {
	end := []string{"\n", "\n", "\r\n"}[r.IntN(3)]
	wide := []int{3, 80, 80, 700, 9_000, 30_000, 200_000}[r.IntN(7)]
	odd := r.IntN(3) // of 100 pieces
	var b []byte
	for left := 0; len(b) < size; {
		if left <= 0 {
			if len(b) > 0 {
				b = append(b, end...)
			}
			left = r.IntN(wide)
			continue
		}
		piece := []string{"word ", "\t", "x", "é", "日本", "🙂", "<&>"}[r.IntN(7)]
		if r.IntN(100) < odd {
			piece = []string{"\xff", "\xe6\x97", "\x80\x80\x80\x80", "\ufffd", "\r", "\x1b[0m", "\xf0\x9f"}[r.IntN(7)]
		}
		b, left = append(b, piece...), left-len(piece)
	}
	switch b = b[:size]; r.IntN(12) {
	case 0:
		if size > 0 {
			b[r.IntN(size)] = 0
		}
	case 1, 2, 3, 4, 5:
		b = append(b, end...)
	}
	return b
}

// anySize is mostly around the limits of an answer.
func anySize(r *rand.Rand) int {
	return []int{r.IntN(300), mcpMaxText - 20 + r.IntN(40), r.IntN(30_000), 60_000 + r.IntN(20_000), r.IntN(400_000)}[r.IntN(5)]
}

func TestMCPReadFileAsWithAnOlderGuest(t *testing.T) {
	s, g := newRealGuest(t)
	r := rand.New(rand.NewPCG(1, 2))
	all := sha256.New() // to compare with another version
	for i := range 150 {
		data := anyText(r, anySize(r))
		g.write(t, "f", data)
		lines := strings.Count(string(data), "\n")
		for _, from := range []int{0, 1 + r.IntN(lines+1), max(1, lines-r.IntN(3)), lines + 1, lines + 2} {
			v := map[string]any{"path": "f"}
			if from > 0 {
				v["offset"] = from
			}
			if r.IntN(2) == 0 {
				v["limit"] = []int{1, 1 + r.IntN(50), lines + 5, 1 << 40}[r.IntN(4)]
			}
			fmt.Fprintln(all, i, from, g.same(s, "read_file", v))
			if t.Failed() {
				t.FailNow()
			}
		}
	}
	t.Logf("answers: %x", all.Sum(nil))
}

func TestMCPReadFileOfWhatIsNoFile(t *testing.T) {
	s, g := newRealGuest(t)
	g.write(t, "big", []byte(strings.Repeat("a line\n", 5_000)))
	g.write(t, "secret", []byte(strings.Repeat("a line\n", 5_000)))
	g.write(t, "huge", nil)
	in := func(name string) string { return filepath.Join(g.work, name) }
	for _, err := range []error{
		os.Chmod(in("secret"), 0),
		os.Truncate(in("huge"), 64<<20+1),
		os.Mkdir(in("dir"), 0o755),
		syscall.Mkfifo(in("fifo"), 0o644),
		os.Symlink("big", in("link")),
		os.Symlink("nowhere", in("dangling")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]string{
		"link": "lines 1-1428 of 5000", "dangling": "no such file", "nothing": "no such file", "huge": "is too large",
		"dir": "is a directory", "fifo": "not a regular file", "big/x": "not a directory", "/dev/null": "not a regular file",
		"secret": "permission denied", // unless root asks
		// They don't know their size, on Linux. Each stays the same between two reads.
		"/proc/version": "", "/proc/self/cmdline": "", "/proc/kallsyms": "", "/proc/self/mem": "",
	} {
		got := g.same(s, "read_file", map[string]any{"path": path})
		if !strings.Contains(got, want) && !(path == "secret" && os.Getuid() == 0) {
			t.Errorf("%s: %.300q, want %q", path, got, want)
		}
	}
}

func TestMCPJobLogsAsWithAnOlderGuest(t *testing.T) {
	s, g := newRealGuest(t)
	r := rand.New(rand.NewPCG(3, 4))
	for range 25 {
		size := anySize(r)
		data := anyText(r, size)
		g.write(t, "f", data)
		job := g.job(s, "cat f")
		for _, offset := range []int{-1, 0, r.IntN(size + 1), max(0, len(data)-r.IntN(20)), len(data) - min(len(data), mcpMaxText), len(data) + 1} {
			v := map[string]any{"action": "logs", "job": job}
			if offset >= 0 {
				v["offset"] = offset
			}
			g.same(s, "job", v)
		}
		if t.Failed() {
			t.FailNow()
		}
	}
}

func TestMCPExecAsWithAnOlderGuest(t *testing.T) {
	s, g := newRealGuest(t)
	r := rand.New(rand.NewPCG(5, 6))
	// What the guest and the tools look for in an output, where they don't
	// expect it.
	marks := []string{
		"\n[safepit: 123 bytes of output left out here]\n", "\n[safepit: 99999999999999999999 bytes of output left out here]\n",
		"\n[safepit: 9223372036854775807 bytes of output left out here]\n", "\n[safepit: ", "\n[... 5 bytes left out here ...]\n", "\ufffd",
	}
	output := func(size int) []byte {
		b := anyText(r, size)
		for range r.IntN(4) - 1 {
			at, m := r.IntN(len(b)+1), marks[r.IntN(len(marks))]
			switch r.IntN(4) {
			case 0: // at the edge of what the guest keeps
				at = max(0, min(len(b), mcpKeepHead-r.IntN(60)))
			case 1:
				at = max(0, len(b)-mcpKeepTail-r.IntN(60))
			}
			b = append(b[:at:at], append([]byte(m), b[at:]...)...)
		}
		return b
	}
	run := func(stdout, stderr []byte) {
		t.Helper()
		g.write(t, "out", stdout)
		g.write(t, "err", stderr)
		command := "cat out"
		if len(stderr) > 0 {
			command = "cat out; cat err >&2"
		}
		got := g.same(s, "exec", map[string]any{"command": command})
		if len(stdout) > mcpMaxText && !strings.Contains(got, "bytes left out here") {
			t.Errorf("%d bytes: nothing is left out", len(stdout))
		}
		if t.Failed() {
			t.FailNow()
		}
	}
	for range 60 {
		run(output(anySize(r)), output(anySize(r)))
		run(output(anySize(r)), nil)
	}
	edge := mcpKeepHead + mcpKeepTail
	for size := edge - 3; size < edge+1200; size += 100 {
		run(output(size), output(300))
	}
	// Such a line in what the guest keeps, before and after what it leaves out.
	for _, at := range []int{mcpKeepHead - 500, 60_000 - 500} {
		x := strings.Repeat("x", 60_000)
		run([]byte(x[:at]+marks[0]+x[at:]), nil)
	}
	// So much that the guest leaves out some of it anyway.
	const most = 8 << 20
	run(output(most+5), output(300))
	run([]byte(strings.Repeat("\xff\xfe", most*3/4)), nil)
}

// The answer about a command that goes on says where its log does, which is
// after all that it printed so far.
func TestMCPExecThatGoesOnSaysWhere(t *testing.T) {
	s, g := newRealGuest(t)
	g.write(t, "out", []byte(strings.Repeat("x", 100_000)))
	for wait := 500; ; wait *= 2 {
		got, _ := s.tool("a", "/mcp/sb1", "exec", args(t, map[string]any{"command": "cat out; touch printed; sleep 60", "wait_ms": wait}))
		_, job, _ := strings.Cut(got, " with job=")
		job, _, _ = strings.Cut(job, " ")
		s.tool("a", "/mcp/sb1", "job", `{"action":"kill","job":`+job+`}`)
		if _, err := os.Stat(filepath.Join(g.work, "printed")); err != nil && wait < 20_000 {
			continue // a slow machine
		}
		if !strings.Contains(got, " and offset=100000 for its end") {
			t.Errorf("%.400s", got)
		}
		return
	}
}

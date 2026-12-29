package gateway

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// toolGuest is a guest with files and jobs. fail, when set, may answer in its
// place.
type toolGuest struct {
	mu    sync.Mutex
	files map[string][]byte
	jobs  []proto.Process
	logs  map[int]string
	fail  func(w http.ResponseWriter, r *http.Request, op string) bool
	kills []string
	// onList runs before every list of the jobs but the first of a call.
	onList func(n int)
	lists  int
}

func (g *toolGuest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, path, _ := strings.Cut(r.URL.Path, "/guest/v1/")
	op := r.Method + " " + path
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fail != nil && g.fail(w, r, op) {
		return
	}
	parts := strings.Split(path, "/")
	switch {
	case op == "GET files":
		b, ok := g.files[r.URL.Query().Get("path")]
		if !ok {
			writeJSON(w, 404, proto.Error{Error: "open: no such file or directory"})
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		_, _ = w.Write(b)
	case op == "PUT files":
		b, _ := io.ReadAll(r.Body)
		g.files[r.URL.Query().Get("path")] = b
		w.WriteHeader(http.StatusNoContent)
	case op == "GET procs":
		g.lists++
		if g.onList != nil {
			g.onList(g.lists)
		}
		writeJSON(w, 200, g.jobs)
	case parts[0] == "procs" && parts[len(parts)-1] == "kill":
		g.kills = append(g.kills, parts[1])
		w.WriteHeader(http.StatusNoContent)
	case parts[0] == "procs" && parts[len(parts)-1] == "log":
		pid, _ := strconv.Atoi(parts[1])
		log, ok := g.logs[pid]
		if !ok {
			writeJSON(w, 404, proto.Error{Error: "no log"})
			return
		}
		from, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		from = min(from, int64(len(log)))
		w.Header().Set(proto.HeaderLogOffset, strconv.FormatInt(from, 10))
		w.Header().Set(proto.HeaderLogEnd, strconv.Itoa(len(log)))
		_, _ = io.WriteString(w, log[from:])
	default:
		http.NotFound(w, r)
	}
}

func newToolServer(t *testing.T) (*testServer, *toolGuest) {
	t.Helper()
	g := &toolGuest{files: map[string][]byte{}, logs: map[int]string{}}
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(g)
	s.addSandbox("sb1", "a")
	return s, g
}

func (g *toolGuest) change(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lists = 0
	f()
}

func (s *testServer) wantTool(failed bool, name, args string, texts ...string) {
	s.t.Helper()
	got, isError := s.tool("a", "/mcp/sb1", name, args)
	if isError != failed {
		s.t.Errorf("%s %s: isError %v, want %v: %s", name, args, isError, failed, got)
	}
	for _, text := range texts {
		if !strings.Contains(got, text) {
			s.t.Errorf("%s %s: %q isn't in %s", name, args, text, got)
		}
	}
}

func proc(pid int, running bool, code int) proto.Process {
	return proto.Process{PID: pid, Cmd: []string{"/bin/sh", "-c", "job\n number " + strconv.Itoa(pid)}, Running: running, ExitCode: code,
		StartedAt: time.Now().Add(-time.Duration(1000-pid) * time.Minute)}
}

func TestMCPJobRefusals(t *testing.T) {
	s, g := newToolServer(t)
	for args, why := range map[string]string{
		`{"action":"stop"}`:                       "action must be",
		`{"action":"kill"}`:                       "job is required",
		`{"action":"logs","job":-1}`:              "job is required",
		`{"action":"logs","job":1,"offset":-1}`:   "offset must not be negative",
		`{"action":"wait","job":1,"wait_ms":-1}`:  "wait_ms must be",
		`{"action":"wait","job":7,"wait_ms":100}`: "there is no job 7. There are no jobs",
	} {
		s.wantTool(true, "job", args, why)
	}
	if len(g.kills) != 0 {
		t.Errorf("killed %v", g.kills)
	}
}

// The jobs that run come first, then the latest, each in one short line.
func TestMCPJobList(t *testing.T) {
	s, g := newToolServer(t)
	s.wantTool(false, "job", `{"action":"list"}`, "There are no jobs")
	long := proc(3, false, 0)
	long.Cmd = []string{"echo", strings.Repeat("é", maxJobCommand)}
	oom, late, signal := proc(4, false, 137), proc(5, false, -1), proc(6, false, -1)
	oom.OOMKilled, late.TimedOut = true, true
	g.jobs = []proto.Process{proc(1, false, 2), proc(2, true, 0), long, oom, late, signal}
	got, _ := s.tool("a", "/mcp/sb1", "job", `{"action":"list"}`)
	lines := strings.Split(strings.TrimSpace(got), "\n")
	want := []string{"Jobs:", "job 2 has been running", "job 6 has ended: killed by a signal", "job 5 has ended: killed after its timeout_ms",
		"job 4 has ended: the sandbox ran out of memory", "job 3 has ended with exit_code 0: echo é", "job 1 has ended with exit_code 2: job number 1"}
	if len(lines) != len(want) {
		t.Fatalf("%s", got)
	}
	for i, w := range want {
		if !strings.HasPrefix(lines[i], w) {
			t.Errorf("line %d: %q, want %q first", i, lines[i], w)
		}
	}
	if l := lines[5]; len(l) > maxJobCommand+60 || !strings.HasSuffix(l, "é...") {
		t.Errorf("a long command isn't cut between two characters: %q", l)
	}

	g.change(func() {
		g.jobs = nil
		for i := range maxJobsListed + 3 {
			g.jobs = append(g.jobs, proc(i+1, false, 0))
		}
	})
	got, _ = s.tool("a", "/mcp/sb1", "job", `{"action":"list"}`)
	if !strings.HasSuffix(strings.TrimSpace(got), "[3 more, all older]") || strings.Contains(got, "job 3 has") || !strings.Contains(got, "job 4 has") {
		t.Errorf("a long list: %s", got)
	}
}

// waiting for a job sees its end, that it is gone, or that nothing answers.
func TestMCPJobWait(t *testing.T) {
	s, g := newToolServer(t)
	g.jobs, g.logs[1] = []proto.Process{proc(1, true, 0)}, "half "
	g.onList = func(n int) {
		if n == 2 {
			g.jobs, g.logs[1] = []proto.Process{proc(1, false, 4)}, "half done\n"
		}
	}
	s.wantTool(false, "job", `{"action":"wait","job":1,"wait_ms":30000}`, "ended with exit_code 4", "half done")

	g.change(func() {
		g.jobs = []proto.Process{proc(1, true, 0)}
		g.onList = func(n int) {
			if n == 2 {
				g.jobs = nil
			}
		}
	})
	s.wantTool(true, "job", `{"action":"wait","job":1,"wait_ms":30000}`, "job 1 is gone")

	g.change(func() {
		g.jobs, g.onList = []proto.Process{proc(1, true, 0)}, nil
		g.fail = func(w http.ResponseWriter, _ *http.Request, op string) bool {
			if op == "GET procs" {
				g.lists++
			}
			if g.lists < 2 {
				return false
			}
			writeJSON(w, 500, proto.Error{Error: "guest is ill"})
			return true
		}
	})
	s.wantTool(true, "job", `{"action":"wait","job":1,"wait_ms":30000}`, "guest is ill")

	g.change(func() {
		g.fail = func(w http.ResponseWriter, _ *http.Request, _ string) bool {
			writeJSON(w, 500, proto.Error{Error: "guest is ill"})
			return true
		}
	})
	s.wantTool(true, "job", `{"action":"list"}`, "guest is ill")
}

// logs waits for output after the offset, not for the end of the job.
func TestMCPJobLogs(t *testing.T) {
	s, g := newToolServer(t)
	g.jobs, g.logs[1] = []proto.Process{proc(1, true, 0)}, "one "
	s.wantTool(false, "job", `{"action":"logs","job":1}`, "been running", "one ", "what comes next starts at offset=4")
	s.wantTool(false, "job", `{"action":"logs","job":1,"wait_ms":30000}`, "one ")
	g.change(func() {
		g.onList = func(n int) {
			if n == 2 {
				g.logs[1] = "one two"
			}
		}
	})
	s.wantTool(false, "job", `{"action":"logs","job":1,"offset":4,"wait_ms":30000}`, "bytes 4 to 7 of 7", "two")
	s.wantTool(false, "job", `{"action":"logs","job":1,"offset":7}`, "nothing new: the output ends at byte 7")

	// Only the last jobs that ended keep their output: that isn't a failure.
	g.change(func() { delete(g.logs, 1); g.jobs = []proto.Process{proc(1, false, 0)}; g.onList = nil })
	s.wantTool(false, "job", `{"action":"logs","job":1}`, "ended with exit_code 0", "its output isn't kept any more")
	g.change(func() { g.jobs = []proto.Process{proc(1, true, 0)} })
	s.wantTool(false, "job", `{"action":"logs","job":1,"wait_ms":30000}`, "its output isn't kept any more")

	g.change(func() {
		g.fail = func(w http.ResponseWriter, _ *http.Request, op string) bool {
			if strings.HasSuffix(op, "/log") {
				writeJSON(w, 500, proto.Error{Error: "disk error"})
				return true
			}
			return false
		}
	})
	s.wantTool(true, "job", `{"action":"logs","job":1}`, "disk error")
	s.wantTool(true, "job", `{"action":"logs","job":1,"wait_ms":30000}`, "disk error")
}

func TestMCPJobKill(t *testing.T) {
	s, g := newToolServer(t)
	g.jobs = []proto.Process{proc(1, true, 0), proc(2, false, 0)}
	g.onList = func(n int) {
		if len(g.kills) > 0 {
			g.jobs[0] = proc(1, false, -1)
		}
	}
	s.wantTool(false, "job", `{"action":"kill","job":1}`, "job 1 was killed")
	s.wantTool(false, "job", `{"action":"kill","job":2}`, "ended with exit_code 0 already", "what it left running")
	if fmt.Sprint(g.kills) != "[1 2]" {
		t.Errorf("killed %v", g.kills)
	}
	g.change(func() {
		g.fail = func(w http.ResponseWriter, _ *http.Request, op string) bool {
			if strings.HasSuffix(op, "/kill") {
				writeJSON(w, 500, proto.Error{Error: "not permitted"})
				return true
			}
			return false
		}
	})
	s.wantTool(true, "job", `{"action":"kill","job":2}`, "not permitted")
}

// A call of edit_file that is refused, or fails, leaves the file as it was.
func TestMCPEditFileRefusals(t *testing.T) {
	s, g := newToolServer(t)
	const text = "a a\r\nb\r\naaa"
	g.files["f"], g.files["big"] = []byte(text), bytes.Repeat([]byte("x"), maxEditSize+1)
	g.files["grow"] = bytes.Repeat([]byte("x"), 1<<20)
	for args, why := range map[string]string{
		`{"old_string":"a","new_string":"b"}`:                                                               "path is required",
		`{"path":"f","old_string":"","new_string":"b"}`:                                                     "old_string is empty",
		`{"path":"f","old_string":"a","new_string":"a"}`:                                                    "are the same",
		`{"path":"none","old_string":"a","new_string":"b"}`:                                                 "no such file",
		`{"path":"big","old_string":"a","new_string":"b"}`:                                                  "too large for edit_file",
		`{"path":"f","old_string":"z","new_string":"b"}`:                                                    "old_string is not in the file",
		`{"path":"f","old_string":"a\nb","new_string":"b"}`:                                                 `the file has \r\n`,
		`{"path":"f","old_string":"aa","new_string":"b"}`:                                                   "old_string is there 2 times, first on line 3",
		`{"path":"grow","replace_all":true,"old_string":"x","new_string":"` + strings.Repeat("y", 9) + `"}`: "would be over 8 MiB",
	} {
		s.wantTool(true, "edit_file", args, why)
	}
	g.change(func() {
		g.fail = func(w http.ResponseWriter, _ *http.Request, op string) bool {
			if op == "PUT files" {
				writeJSON(w, 500, proto.Error{Error: "no space left on device"})
				return true
			}
			return false
		}
	})
	s.wantTool(true, "edit_file", `{"path":"f","old_string":"b","new_string":"c"}`, "no space left")
	if string(g.files["f"]) != text || len(g.files["grow"]) != 1<<20 {
		t.Errorf("a refused edit changed a file: %q", g.files["f"])
	}
	g.change(func() { g.fail = nil })
	s.wantTool(false, "edit_file", `{"path":"f","old_string":"b","new_string":"c"}`, "replaced once in f, on line 2")
	s.wantTool(false, "edit_file", `{"path":"f","old_string":"a","new_string":"d","replace_all":true}`, "replaced 5 times in f, first on line 1")
	if got := string(g.files["f"]); got != "d d\r\nc\r\nddd" {
		t.Errorf("%q", got)
	}
}

// A file whose answer is cut must not be written back without its end.
func TestMCPEditFileOfACutAnswer(t *testing.T) {
	s, g := newToolServer(t)
	g.files["f"] = []byte("start end")
	g.fail = func(w http.ResponseWriter, _ *http.Request, op string) bool {
		if op != "GET files" {
			return false
		}
		w.Header().Set("Content-Length", "9")
		_, _ = io.WriteString(w, "start")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	s.wantTool(true, "edit_file", `{"path":"f","old_string":"start","new_string":"begin"}`)
	if got := string(g.files["f"]); got != "start end" {
		t.Errorf("the file is now %q", got)
	}
}

// The tools that make and end sandboxes, with a store that fails: nothing is
// left behind, and the text of the store isn't shown.
func TestMCPLifecycleFailures(t *testing.T) {
	st := newBadStore()
	s, node := snapServer(t, st)
	id := s.make("a", `{}`)
	for _, tc := range []struct{ name, args, method string }{
		{"create_sandbox", `{}`, "CreateSandbox"},
		{"fork_sandbox", `{"sandbox_id":"` + id + `"}`, "GetSandbox"},
		{"fork_sandbox", `{"sandbox_id":"` + id + `"}`, "CreateSandbox"},
		{"stop_sandbox", `{"sandbox_id":"` + id + `"}`, "GetSandbox"},
		{"list_sandboxes", `{}`, "ListSandboxes"},
	} {
		if got, failed := s.tool("a", "/mcp", tc.name, `{"node":"n1"}`); !failed || !strings.Contains(got, "node") {
			t.Errorf("%s took an argument it doesn't have: %q", tc.name, got)
		}
		st.breaks(tc.method, 1)
		got, failed := s.tool("a", "/mcp", tc.name, tc.args)
		if !failed || got == "" || strings.Contains(got, "chaos") {
			t.Errorf("%s without %s: %v %q", tc.name, tc.method, failed, got)
		}
		st.mend()
		st.only(t, tc.name, id)
		if _, n := node.has(); n != 1 {
			t.Errorf("%s without %s: %d sandboxes on the node", tc.name, tc.method, n)
		}
	}
	for _, name := range []string{"fork_sandbox", "stop_sandbox"} {
		if got, failed := s.tool("a", "/mcp", name, `{}`); !failed || !strings.Contains(got, "sandbox_id is required") {
			t.Errorf("%s: %q", name, got)
		}
		if got, failed := s.tool("a", "/mcp", name, `{"sandbox_id":"sbnone"}`); !failed || !strings.Contains(got, "not found") {
			t.Errorf("%s: %q", name, got)
		}
	}
	child := s.sandboxOf("a", "fork_sandbox", `{"sandbox_id":"`+id+`"}`)
	if got, failed := s.tool("a", "/mcp", "stop_sandbox", `{"sandbox_id":"`+child.SandboxID+`"}`); failed {
		t.Error(got)
	}
	st.only(t, "at the end", id)
}

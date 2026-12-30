package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

func TestClip(t *testing.T) {
	long := "first\n" + strings.Repeat("🙂é", 20_000) + "\nlast"
	for limit := 1000; limit < 1010; limit++ {
		got := clip(long, limit)
		head, rest, ok := strings.Cut(got, "\n[... ")
		n, tail, ok2 := strings.Cut(rest, " bytes left out here ...]\n")
		if !ok || !ok2 || !utf8.ValidString(got) || len(head)+len(tail) > limit || len(head)+len(tail) < limit-8 ||
			!strings.HasPrefix(long, head) || !strings.HasSuffix(long, tail) || n != fmt.Sprint(len(long)-len(head)-len(tail)) {
			t.Fatalf("limit %d: %d bytes, %.60q ... %q", limit, len(got), got, got[len(got)-20:])
		}
	}
	if got := clip("short", 5); got != "short" {
		t.Errorf("%q", got)
	}
	// What the guest left out counts too.
	cut := strings.Repeat("a", 5000) + "\n[safepit: 1000000 bytes of output left out here]\n" + strings.Repeat("b", 5000)
	if got := clip(cut, 1000); !strings.Contains(got, "[... 1009000 bytes left out here ...]") || strings.Contains(got, "safepit") {
		t.Errorf("cut twice: %q", got[490:560])
	}
}

func TestClipBothSharesTheRoom(t *testing.T) {
	x := func(n int) string { return strings.Repeat("x", n) }
	for _, tc := range []struct{ out, err, wantOut, wantErr int }{
		{10, 20, 10, 20},
		{mcpMaxText, 0, mcpMaxText, 0},
		{1 << 20, 100, mcpMaxText - 100, 100},
		{100, 1 << 20, 100, mcpMaxText - 100},
		{1 << 20, 1 << 20, mcpMaxText / 2, mcpMaxText / 2},
		{mcpMaxText, 1, mcpMaxText - 1, 1},
	} {
		a, b, cut := clipBoth(x(tc.out), x(tc.err))
		if n, m := strings.Count(a, "x"), strings.Count(b, "x"); n != tc.wantOut || m != tc.wantErr || cut != (tc.out+tc.err > mcpMaxText) {
			t.Errorf("%d and %d: %d and %d, cut %v", tc.out, tc.err, n, m, cut)
		}
	}
}

func TestExecText(t *testing.T) {
	big := strings.Repeat("x", 100_000)
	for name, tc := range map[string]struct {
		args   toolArgs
		res    proto.ExecResult
		want   []string
		not    []string
		failed bool
	}{
		"nothing found": {res: proto.ExecResult{ExitCode: 1}, want: []string{"exit_code: 1\n"}},
		"could not start": {res: proto.ExecResult{ExitCode: -1, Error: "chdir /x: no such file or directory"},
			want: []string{"could not start: chdir /x"}, failed: true},
		"in the background": {args: toolArgs{Background: true}, res: proto.ExecResult{PID: 7}, want: []string{"job 7"}},
		"not in the background": {args: toolArgs{Background: true}, res: proto.ExecResult{ExitCode: -1, Error: "no"},
			want: []string{"could not start: no"}, failed: true},
		"killed by a signal": {res: proto.ExecResult{ExitCode: -1, Error: "signal: killed"}, want: []string{"exit_code: -1\nerror: signal: killed\n"}},
		"out of memory":      {res: proto.ExecResult{ExitCode: -1, Error: "signal: killed", OOMKilled: true}, want: []string{"ran out of memory"}},
		"timed out": {res: proto.ExecResult{ExitCode: -1, TimedOut: true, Error: "timed out", DurationMs: 1500, Stdout: "so far"},
			want: []string{"timed out: killed after 1.5 s", "timeout_ms", "so far"}, failed: true},
		"left a process": {res: proto.ExecResult{ExitCode: -1, Error: "exec: WaitDelay expired before I/O complete"},
			want: []string{"exit_code: 0\n", "background=true"}, not: []string{"WaitDelay"}},
		"still running": {res: proto.ExecResult{Running: true, PID: 12, DurationMs: 45_012, Stdout: "ab\n", Stderr: "é"},
			want: []string{"still running after 45 s", "job 12", "job=12 and offset=5", "ab\n"}, not: []string{"exit_code"}},
		"still running, not UTF-8": {res: proto.ExecResult{Running: true, PID: 12, Stdout: "\ufffd"}, want: []string{"job=12 for"}, not: []string{"offset"}},
		"still running, much": {res: proto.ExecResult{Running: true, PID: 12, Stdout: big},
			want: []string{"output truncated", "job with action=logs and offset=3000 goes on from the gap", "offset=100000"}},
		"much": {res: proto.ExecResult{Stdout: big, Stderr: "the error\n"}, want: []string{"output truncated", "/tmp/out", "left out here", "the error\n"}, not: []string{"read_file with path"}},
		"a file": {args: toolArgs{Command: "cat src/a.log"}, res: proto.ExecResult{Stdout: strings.Repeat("0123456\n", 5000)},
			want: []string{"read_file with path=src/a.log and offset=376 goes on from the gap", "grep -n"}, not: []string{"/tmp/out"}},
		"an older guest": {res: proto.ExecResult{Stdout: big, Truncated: true}, want: []string{"output truncated: its end is lost"}},
	} {
		text, failed := execText(tc.args, tc.res)
		if failed != tc.failed || len(text) > mcpMaxText+1000 {
			t.Errorf("%s: failed %v, %d bytes: %.300q", name, failed, len(text), text)
		}
		for _, w := range tc.want {
			if !strings.Contains(text, w) {
				t.Errorf("%s: no %q in %.300q", name, w, text)
			}
		}
		for _, w := range tc.not {
			if strings.Contains(text, w) {
				t.Errorf("%s: %q in %.300q", name, w, text)
			}
		}
	}
}

func TestReadWindow(t *testing.T) {
	numbered := func(n int) string {
		var b strings.Builder
		for i := 1; i <= n; i++ {
			fmt.Fprintf(&b, "line %d\n", i)
		}
		return b.String()
	}
	wide := "a\n" + strings.Repeat("é", 100_000) + "\nz\n"
	for name, tc := range map[string]struct {
		file          string
		from, lines   int
		text, note    string // note is a part of the last line
		failed, whole bool
		asked         bool // for that many lines
	}{
		"whole":              {file: "a\nb\n", from: 1, lines: 10, text: "a\nb\n", whole: true},
		"no last line break": {file: "a\nb", from: 1, lines: 2, text: "a\nb", whole: true},
		"empty":              {file: "", from: 1, lines: 10, note: "is empty]"},
		"only a line break":  {file: "\n", from: 1, lines: 10, text: "\n", whole: true},
		"some lines":         {file: numbered(5000), from: 3, lines: 2, asked: true, text: "line 3\nline 4\n", note: "[lines 3-4 of 5000, 48 KB in all; go on with offset=5]"},
		"not all by itself":  {file: numbered(5000), from: 3, lines: 2, text: "line 3\nline 4\n", note: "; go on with offset=5, or find a line with grep -n]"},
		"the last lines":     {file: numbered(5), from: 5, lines: 9, text: "line 5\n", note: "[lines 5-5 of 5, 35 bytes in all]"},
		"after the end":      {file: numbered(5), from: 6, lines: 1, note: "has only 5 lines", failed: true},
		"a long line":        {file: wide, from: 2, lines: 5, text: strings.Repeat("é", 500) + "\n", note: "[line 2 of 3 is 200001 bytes long, and only its first 1000 are here; read on with exec: sed -n 2p f | tail -c +1001 | head -c 9000; go on with offset=3]"},
		"before a long line": {file: wide, from: 1, lines: 5, text: "a\n", asked: true, note: "[lines 1-1 of 3, 200 KB in all; go on with offset=2, or find a line with grep -n]"},
		"not UTF-8":          {file: "caf\xe9\n", from: 1, lines: 5, text: "caf\ufffd\n", note: "not all of it is UTF-8"},
	} {
		for how, r := range map[string]io.Reader{"at once": strings.NewReader(tc.file), "in halves": iotest.HalfReader(strings.NewReader(tc.file))} {
			w, err := guest.ReadWindow(r, tc.from, tc.lines, 1001)
			if err != nil {
				t.Fatal(err)
			}
			got, failed := showWindow(w, "f", tc.from, tc.asked)
			rest, ok := strings.CutPrefix(got, tc.text)
			if !ok || failed != tc.failed || !strings.Contains(rest, tc.note) || tc.whole != (rest == "") {
				t.Errorf("%s, %s: %v %.200q ... %q", name, how, failed, got, rest)
			}
		}
	}
	if w, err := guest.ReadWindow(bytes.NewReader([]byte("\x7fELF\x00\x01")), 1, 1, 100); err != nil || !w.Binary {
		t.Errorf("binary: %+v %v", w, err)
	}
	if _, err := guest.ReadWindow(io.MultiReader(strings.NewReader("a\n"), iotest.ErrReader(io.ErrUnexpectedEOF)), 1, 1, 100); err == nil {
		t.Error("a file that was cut looks whole")
	}
	// Following the offsets reads every line once.
	file, all := numbered(3000), ""
	for from := 1; from <= 3000; {
		w, err := guest.ReadWindow(strings.NewReader(file), from, 2000, 1000)
		if err != nil || w.Last < from || len(w.Text) > 1000 {
			t.Fatalf("from %d: %+v, %v", from, w, err)
		}
		all, from = all+string(w.Text), w.Last+1
	}
	if all != file {
		t.Error("the parts aren't the file")
	}
}

func TestCheckArgs(t *testing.T) {
	tool := func(name string) mcpTool {
		for _, tl := range mcpGlobalTools {
			if tl.Name == name {
				return tl
			}
		}
		t.Fatal(name)
		return mcpTool{}
	}
	for _, tc := range []struct{ tool, args, want string }{
		{"exec", `{"sandbox_id":"a","command":"b","timeout":5}`, "unknown argument timeout; did you mean timeout_ms? exec takes sandbox_id, command, background, cwd, timeout_ms, user, wait_ms"},
		{"exec", `{"sandbox_id":"a","cmd":"b"}`, "unknown argument cmd; did you mean command?"},
		{"exec", `{"sandbox_id":"a","Command":"b"}`, "unknown argument Command; did you mean command?"},
		{"exec", `{"sandbox_id":"a","command":"b","env":{}}`, "unknown argument env. exec takes"},
		{"exec", `{"sandbox_id":"a","command":"b","run_in_background":true}`, "did you mean background?"},
		{"exec", `{"sandbox_id":"a"}`, "command is required"},
		{"exec", `{"sandbox_id":"a","command":null}`, "command is required"},
		{"exec", `{"sandbox_id":"a","command":"b","timeout_ms":"5"}`, "timeout_ms must be an integer"},
		{"exec", `{"sandbox_id":"a","command":"b","timeout_ms":5.5}`, "timeout_ms must be an integer"},
		{"exec", `{"sandbox_id":"a","command":"b","background":"yes"}`, "background must be true or false"},
		{"exec", `{"sandbox_id":"a","command":"b","cwd":null}`, ""},
		{"exec", ` {"sandbox_id":"a","command":"b","wait_ms":5} `, ""},
		{"read_file", `{"sandbox_id":"a","file_path":"b"}`, "did you mean path?"},
		{"edit_file", `{"sandbox_id":"a","path":"b","old_str":"c","new_string":"d"}`, "did you mean old_string?"},
		{"write_file", `{"sandbox_id":"a","path":"b"}`, "content is required"},
		{"write_file", `{"sandbox_id":"a","path":"b","content":""}`, ""},
		{"job", `{"sandbox_id":"a","action":"logs","pid":5}`, "did you mean job?"},
		{"create_sandbox", `{"egress":{}}`, "set by the owner of the API key"},
		{"create_sandbox", ``, ""},
		{"create_sandbox", `null`, ""},
		{"list_sandboxes", `{"x":1}`, "unknown argument x. list_sandboxes takes none"},
		{"list_sandboxes", `[]`, "must be a JSON object"},
	} {
		if got := checkArgs(tool(tc.tool), json.RawMessage(tc.args)); !strings.Contains(got, tc.want) || (got == "") != (tc.want == "") {
			t.Errorf("%s %s: %q, want %q", tc.tool, tc.args, got, tc.want)
		}
	}
	long := `{"` + strings.Repeat("é", 5000) + `":1}`
	if got := checkArgs(tool("exec"), json.RawMessage(long)); len(got) > 300 || !utf8.ValidString(got) {
		t.Errorf("a long name: %d bytes", len(got))
	}
}

// The list of the tools is in the context of every request a model makes.
func TestToolsListStaysSmall(t *testing.T) {
	for url, tc := range map[string]struct {
		tools []mcpTool
		most  int
	}{"/mcp/{id}": {mcpTools, 5400}, "/mcp": {mcpGlobalTools, 7850}} {
		b, err := json.Marshal(tc.tools)
		if err != nil || len(b) > tc.most {
			t.Errorf("%s: %d bytes, want at most %d (%v)", url, len(b), tc.most, err)
		}
	}
}

// The end has more room than the beginning: what went wrong stands there.
func TestClipLeavesMoreRoomForTheEnd(t *testing.T) {
	got := clip(strings.Repeat("a", 50_000)+strings.Repeat("z", 50_000), 10_000)
	if a, b := strings.Count(got, "a"), strings.Count(got, "z"); a != 3000 || b != 7000 {
		t.Errorf("%d of the beginning, %d of the end", a, b)
	}
}

// The cases that the tools of the SDKs share with these (sdk/testdata/tools.json):
// what is cut, where, and how to get the rest. That depends on the command: what
// is in a file already doesn't have to be sent to one.
func TestSharedToolCases(t *testing.T) {
	raw, err := os.ReadFile("../../sdk/testdata/tools.json")
	if err != nil {
		t.Fatal(err)
	}
	// {{x*3}} in the file stands for xxx.
	raw = regexp.MustCompile(`\{\{(.+?)\*(\d+)\}\}`).ReplaceAllFunc(raw, func(m []byte) []byte {
		at := bytes.LastIndexByte(m, '*')
		n, _ := strconv.Atoi(string(m[at+1 : len(m)-2]))
		return bytes.Repeat(m[2:at], n)
	})
	var shared struct {
		Cases []struct {
			Name, Tool, Text string
			MCP              bool
			IsError          bool `json:"is_error"`
			Input            json.RawMessage
			Answers          []struct {
				JSON json.RawMessage
				Text string
			}
		}
		Rest []struct {
			Input toolArgs
			Text  string
		}
	}
	if err := json.Unmarshal(raw, &shared); err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, tc := range shared.Cases {
		if !tc.MCP {
			continue
		}
		ran++
		var a toolArgs
		if err := json.Unmarshal(tc.Input, &a); err != nil {
			t.Fatal(tc.Name, err)
		}
		var text string
		var failed bool
		switch answer := tc.Answers[0]; tc.Tool {
		case "exec":
			var res proto.ExecResult
			if err := json.Unmarshal(answer.JSON, &res); err != nil {
				t.Fatal(tc.Name, err)
			}
			text, failed = execText(a, res)
		case "read_file":
			from, lines := 1, mcpFileLines
			if a.Offset != nil {
				from = int(*a.Offset)
			}
			if a.Limit != nil {
				lines = *a.Limit
			}
			w, err := guest.ReadWindow(strings.NewReader(answer.Text), from, lines, mcpMaxText)
			if err != nil {
				t.Fatal(tc.Name, err)
			}
			text, failed = showWindow(w, a.Path, from, a.Limit != nil)
		case "list_files":
			var list []proto.FileEntry
			if err := json.Unmarshal(answer.JSON, &list); err != nil {
				t.Fatal(tc.Name, err)
			}
			text = listText(list, len(list))
		}
		if text != tc.Text || failed != tc.IsError {
			t.Errorf("%s: %v, %d bytes, want %d:\n%.300q, want\n%.300q", tc.Name, failed, len(text), len(tc.Text), text, tc.Text)
		}
	}
	if ran < 10 || len(shared.Rest) < 20 {
		t.Errorf("only %d cases, and %d of the rest", ran, len(shared.Rest))
	}
	for _, tc := range shared.Rest {
		if got := restOf(tc.Input, "one\ntwo\nth"); got != tc.Text {
			t.Errorf("%+v:\n%q, want\n%q", tc.Input, got, tc.Text)
		}
	}
}

// The instructions are paid for like the list of the tools.
func TestInstructionsStaySmall(t *testing.T) {
	s := newMCPServer(t)
	for path, most := range map[string]int{"/mcp/sb1": 420, "/mcp": 520} {
		text, _ := s.mcp(path, mcpReq{method: "server/discover"}).Result["instructions"].(string)
		if text == "" || len(text) > most {
			t.Errorf("%s: %d bytes, want at most %d: %s", path, len(text), most, text)
		}
	}
}

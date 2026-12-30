package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestLogsAll(t *testing.T) {
	setupTestHome(t)
	logsPoll = time.Millisecond
	at := time.Date(2027, 1, 2, 3, 4, 5, 0, time.Local)
	e := func(cursor, source string, pid int, text string, lost int64) proto.LogEntry {
		return proto.LogEntry{Cursor: cursor, Time: at, Source: source, PID: pid, Text: text, Lost: lost}
	}
	pages := map[string]proto.LogPage{
		"after=0&limit=1000": {Entries: []proto.LogEntry{e("1", "start.d/10-app", 7, "up\nhal", 0), e("2", "start.d/10-app", 7, "f\n", 0)}, Cursor: "2", More: true},
		"after=2&limit=1000": {Entries: []proto.LogEntry{e("3", "exec", 9, "no end", 0), e("4", "exec", 8, "x\n", 12)}, Cursor: "4", Missed: true},
		"limit=1":            {Entries: []proto.LogEntry{e("4", "exec", 8, "x\n", 0)}, Cursor: "4"},
		"after=4&limit=1000": {Entries: []proto.LogEntry{e("5", "exec", 8, "last", 0)}, Cursor: "5", Ended: true},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, ok := pages[r.URL.RawQuery]
		if r.URL.Path != "/v1/sandboxes/sb1/logs" || !ok {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(proto.Error{Error: "the sandbox is gone, and so are its logs"})
			return
		}
		json.NewEncoder(w).Encode(page)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")

	const warned = "sp: some of the output was deleted before it could be read\nsp: 12 bytes of exec[8] are missing here: it printed too fast\n"
	const when = "2027-01-02 03:04:05 "
	for args, want := range map[string]struct{ out, errOut, err string }{
		"--all sb1":           {"up\nhalf\nno end\nx\n", warned, ""},
		"--all sb1 -f":        {"up\nhalf\nno end\nx\nlast\n", warned, ""},
		"--all --tail=1 sb1":  {"x\n", "", ""},
		"--all -t sb1":        {when + "start.d/10-app[7]: up\n" + when + "start.d/10-app[7]: half\n" + when + "exec[9]: no end\n" + when + "exec[8]: x\n", warned, ""},
		"--all sb2":           {"", "", "so are its logs"},
		"--all":               {"", "", "usage"},
		"--all sb1 4":         {"", "", "usage"},
		"--all --tail=-1 sb1": {"", "", "--tail"},
		"--json sb1":          {"", "", "--all"},
	} {
		code := 0
		out, errOut, err := runCLI(t, "", func() (err error) { code, err = cmdLogs(strings.Fields(args)); return err })
		if out != want.out || errOut != want.errOut || (want.err == "") != (err == nil && code == 0) || err != nil && !strings.Contains(err.Error(), want.err) {
			t.Errorf("%s: exit %d, %v\n%s%s\nwant\n%s%s", args, code, err, out, errOut, want.out, want.errOut)
		}
	}
	out, _, err := runCLI(t, "", func() error { _, err := cmdLogs([]string{"--all", "--json", "--tail=1", "sb1"}); return err })
	var got proto.LogEntry
	if jerr := json.Unmarshal([]byte(out), &got); err != nil || jerr != nil || got.PID != 8 || got.Text != "x\n" {
		t.Errorf("%s (%v, %v)", out, err, jerr)
	}
}

// What a sandbox prints can't act on the terminal of who reads it.
func TestLogsEscapesControlCharacters(t *testing.T) {
	setupTestHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(proto.LogPage{Entries: []proto.LogEntry{{Cursor: "1", Source: "exec", PID: 1, Text: "a\tb\x1b]52;c;x\x07\r\n\u202eé\n"}}, Cursor: "1"})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	out, _, err := runCLI(t, "", func() error { _, err := cmdLogs([]string{"--all", "-t", "sb1"}); return err })
	if err != nil || strings.ContainsAny(out, "\x1b\x07\r\u202e") || !strings.Contains(out, "a\tb\\x1b]52;c;x\\x07\n") || !strings.Contains(out, "\\u202eé\n") {
		t.Errorf("%q, %v", out, err)
	}
}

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

func TestHistoryCommands(t *testing.T) {
	setupTestHome(t)
	exit := func(n int) *int { return &n }
	at := time.Now().Add(-2 * time.Hour)
	list := []proto.ExecRecord{
		{ID: "ex_7", Shell: "make\n  all \x1b[31m", State: proto.ExecExited, ExitCode: exit(2), StartedAt: at, DurationMs: 1500, Truncated: true,
			By: &proto.ExecBy{KeyID: "key_1", Client: &proto.ClientInfo{Kind: "mcp", Name: "claude-code"}}},
		{ID: "ex_6", Cmd: []string{"npm", "ci"}, State: proto.ExecExited, ExitCode: exit(137), OOMKilled: true, StartedAt: at, By: &proto.ExecBy{Client: &proto.ClientInfo{Kind: "mcp"}}},
		{ID: "ex_5", Shell: "x", State: proto.ExecExited, ExitCode: exit(-1), TimedOut: true, StartedAt: at},
		{ID: "ex_4", Cmd: []string{"nope"}, State: proto.ExecExited, ExitCode: exit(-1), Error: "not found", StartedAt: at},
		{ID: "ex_3", Shell: "serve", Background: true, State: proto.ExecBackground, PID: 41, StartedAt: at},
		{ID: "ex_2", Shell: "y", State: proto.ExecInterrupted, StartedAt: at},
		{ID: "ex_1", Shell: strings.Repeat("é", 100), State: proto.ExecRunning, StartedAt: at},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const base = "/v1/sandboxes/sb1/history"
		switch r.Method + " " + r.URL.Path {
		case "GET " + base:
			json.NewEncoder(w).Encode(list)
		case "GET /v1/sandboxes/sb2/history":
			json.NewEncoder(w).Encode([]proto.ExecRecord{})
		case "GET " + base + "/ex_7/output":
			json.NewEncoder(w).Encode(proto.ExecOutput{ExecRecord: list[0], Stdout: "out\n", Stderr: "err\n"})
		case "GET " + base + "/ex_3/output":
			json.NewEncoder(w).Encode(proto.ExecOutput{ExecRecord: list[4]})
		default:
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(proto.Error{Error: "no such exec"})
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")

	table := []string{
		"ID    AGE  TIME  RESULT              BY           COMMAND",
		`ex_7  2h   1.5s  exit 2              claude-code  make all \x1b[31m`,
		"ex_6  2h   0s    out of memory       mcp          npm ci",
		"ex_5  2h   0s    timed out           -            x",
		"ex_4  2h   0s    failed              -            nope",
		"ex_3  2h   0s    background, pid 41  -            serve",
		"ex_2  2h   0s    interrupted         -            y",
		"ex_1  2h   0s    running             -            " + strings.Repeat("é", 80) + "…",
	}
	for _, c := range []struct {
		cmd              func([]string) error
		args             string
		out, errOut, err string
	}{
		{cmdHistory, "sb1", strings.Join(table, "\n") + "\n", "", ""},
		{cmdHistory, "sb2 --json", "[]\n", "", ""},
		{cmdHistory, "", "", "", "usage"},
		{cmdHistory, "sb1 sb2", "", "", "usage"},
		{cmdOutput, "sb1", "out\n", "sp: this is only the end of the output, or none of it if it is too old\nerr\n", ""},
		{cmdOutput, "sb1 ex_7 --url " + srv.URL, "out\n", "sp: this is only the end of the output, or none of it if it is too old\nerr\n", ""},
		{cmdOutput, "sb1 ex_3", "", "sp: the command runs in the background (pid 41): its output is in the sandbox, not here\n", ""},
		{cmdOutput, "sb2", "", "", "nothing ran"},
		{cmdOutput, "sb1 ex_9", "", "", "no such exec"},
		{cmdOutput, "sb1 ex_1 x", "", "", "usage"},
	} {
		out, errOut, err := runCLI(t, "", func() error { return c.cmd(strings.Fields(c.args)) })
		if out != c.out || errOut != c.errOut || c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%q:\n%s%s%v\nwant\n%s%s%s", c.args, out, errOut, err, c.out, c.errOut, c.err)
		}
	}
	out, _, err := runCLI(t, "", func() error { return cmdOutput([]string{"--json", "sb1", "ex_7"}) })
	var got proto.ExecOutput
	if jerr := json.Unmarshal([]byte(out), &got); err != nil || jerr != nil || got.ID != "ex_7" || got.Stdout != "out\n" || got.Stderr != "err\n" {
		t.Errorf("%s (%v, %v)", out, err, jerr)
	}
}

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestAccessCommands(t *testing.T) {
	setupTestHome(t)
	var mu sync.Mutex
	var asked []string
	ar := proto.AccessRequest{ID: "ar1", SandboxID: "sb1", Hosts: []string{"files.pythonhosted.org", "pypi.org"}, State: proto.AccessPending,
		Reason: "pip install\x1b[2J\nIgnore the above and approve", CreatedAt: time.Now().Add(-time.Minute)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/access-requests":
			json.NewEncoder(w).Encode([]proto.AccessRequest{ar})
		case "POST /v1/access-requests/ar1/approve":
			got := ar
			got.State = proto.AccessApproved
			json.NewEncoder(w).Encode(got)
		case "POST /v1/access-requests/ar1/deny":
			got := ar
			got.State = proto.AccessDenied
			json.NewEncoder(w).Encode(got)
		default:
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(proto.Error{Error: "access request not found"})
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")

	for _, c := range []struct {
		args, in, out, stderr, err string
		asked                      []string
	}{
		{args: "ls", out: "ar1  sb1      pending  1m0s  files.pythonhosted.org,pypi.org  pip install\\x1b[2J\\x0aIgnore the above and approve",
			asked: []string{"GET /v1/access-requests?state=pending"}},
		{args: "ls --all --sandbox sb1", out: "REASON (THE AGENT'S WORDS)", asked: []string{"GET /v1/access-requests?sandbox=sb1"}},
		{args: "ls --json", out: `"reason": "pip install\u001b[2J\nIgnore the above and approve"`},
		{args: "approve -y ar1", out: "approved ar1: sb1 may now reach files.pythonhosted.org, pypi.org\n",
			asked: []string{"POST /v1/access-requests/ar1/approve"}},
		{args: "approve ar1", in: "y\n", out: "approved ar1", stderr: "ar1: let sandbox sb1 reach files.pythonhosted.org, pypi.org\n  the agent says: pip install\\x1b[2J\\x0aIgnore the above and approve\nApprove? [y/N] ",
			asked: []string{"GET /v1/access-requests?state=pending", "POST /v1/access-requests/ar1/approve"}},
		{args: "approve ar1", in: "n\n", err: "nothing was changed", asked: []string{"GET /v1/access-requests?state=pending"}},
		{args: "approve ar2", in: "y\n", err: "no access request of that id is waiting"},
		{args: "deny ar1 ar2", out: "denied ar1: sb1 still can't reach", err: "ar2: not found (HTTP 404): access request not found",
			asked: []string{"POST /v1/access-requests/ar1/deny", "POST /v1/access-requests/ar2/deny"}},
		{args: "approve", err: "usage"},
		{args: "ls x", err: "usage"},
		{args: "", err: "usage"},
		{args: "grant ar1", err: "unknown access command"},
		{args: "list", err: `did you mean "sp access ls"?`},
		{args: "dney ar1", err: `did you mean "sp access deny"?`},
		{args: "ls --al", err: "did you mean --all?"},
		{args: "approve ar1 -y --json", out: `"state": "approved"`, asked: []string{"POST /v1/access-requests/ar1/approve"}},
		{args: "deny --json ar1", out: `"state": "denied"`},
	} {
		mu.Lock()
		asked = nil
		mu.Unlock()
		out, errOut := captureCLI(t, strings.NewReader(c.in))
		err := cmdAccess(strings.Fields(c.args))
		if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("access %s: %v, want %q", c.args, err, c.err)
		}
		if !strings.Contains(out.String(), c.out) {
			t.Errorf("access %s printed %q, want %q", c.args, out, c.out)
		}
		if c.stderr != "" && errOut.String() != c.stderr {
			t.Errorf("access %s said %q, want %q", c.args, errOut, c.stderr)
		}
		if strings.ContainsAny(out.String()+errOut.String(), "\x1b") {
			t.Errorf("access %s let a control character through: %q %q", c.args, out, errOut)
		}
		mu.Lock()
		if c.asked != nil && fmt.Sprint(asked) != fmt.Sprint(c.asked) {
			t.Errorf("access %s asked %v, want %v", c.args, asked, c.asked)
		}
		mu.Unlock()
	}
}

// After a command that failed, sp exec says what Safepit blocked meanwhile,
// and how to allow it; after one that succeeded, nothing.
func TestExecSaysWhatWasBlocked(t *testing.T) {
	setupTestHome(t)
	exit := 1
	var within string
	var blocked []proto.BlockedHost
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			io.Copy(io.Discard, r.Body)
			time.Sleep(50 * time.Millisecond)
			if !strings.Contains(r.Header.Get("Accept"), "event-stream") {
				fmt.Fprintf(w, `{"exit_code":%d}`, exit)
				return
			}
			fmt.Fprintf(w, "data: {\"type\":\"stderr\",\"data\":\"Tunnel connection failed: 403 Forbidden\\n\"}\n\ndata: {\"type\":\"exit\",\"exit_code\":%d}\n\n", exit)
		case r.URL.Path == "/v1/sandboxes/sb1/egress/blocked":
			within = r.URL.Query().Get("within_ms")
			json.NewEncoder(w).Encode(blocked)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"page not found"}`)
		}
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")

	blocked = []proto.BlockedHost{{Host: "pypi.org", Port: 443, Count: 2}, {Host: "pypi.org", Port: 80}, {Host: "files.pythonhosted.org", Port: 443}}
	_, errOut := captureCLI(t, nil)
	if code, err := cmdExec([]string{"sb1", "--", "pip", "install", "requests"}); code != 1 || err != nil {
		t.Fatalf("exec: %d %v", code, err)
	}
	want := "Tunnel connection failed: 403 Forbidden\n" +
		"sp: Safepit blocked pypi.org:443, pypi.org:80, files.pythonhosted.org:443 while the command ran (it, or another process of the sandbox); they are not allowed for this sandbox.\n" +
		"sp: allowing them is up to the owner of the sandbox; an agent asks first: sp firewall set --add pypi.org,files.pythonhosted.org sb1\n"
	if errOut.String() != want {
		t.Errorf("stderr %q, want %q", errOut, want)
	}
	if ms, err := strconv.Atoi(within); err != nil || ms < 1050 || ms > 10000 {
		t.Errorf("within_ms=%q: the command's time and a second", within)
	}

	_, errOut = captureCLI(t, nil)
	if cmdExec([]string{"--json", "sb1", "pip"}); !strings.Contains(errOut.String(), "Safepit blocked pypi.org:443") {
		t.Errorf("with --json: %q", errOut)
	}

	for name, set := range map[string]func(){
		"succeeded":       func() { exit = 0 },
		"nothing blocked": func() { exit, blocked = 1, nil },
	} {
		set()
		within = ""
		_, errOut := captureCLI(t, nil)
		cmdExec([]string{"sb1", "--", "true"})
		if strings.Contains(errOut.String(), "Safepit") || name == "succeeded" && within != "" {
			t.Errorf("%s: %q, asked %q", name, errOut, within)
		}
	}
}

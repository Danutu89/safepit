package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A sandbox that is made for one command, from the create to its end: what the
// command read is nowhere on the disk of the server.
func TestRunInARealSandbox(t *testing.T) {
	const secret = "find-what-the-command-read"
	dir := t.TempDir()
	a, c := start(t, app.Config{AdminListen: "127.0.0.1:0", DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db"), ReaperInterval: 50 * time.Millisecond})
	token, prefix := gateway.NewAdminToken()
	if err := a.Store.CreateAdminToken(t.Context(), store.AdminToken{ID: gateway.NewAdminID(), Hash: store.HashKey(token), Prefix: prefix, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	admin := &api{t: t, base: a.AdminURL, key: token, hc: c.hc}

	run := func(r proto.RunRequest) (sb proto.Sandbox) {
		t.Helper()
		if code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{Run: &r}); code != http.StatusCreated {
			t.Fatalf("%d %s", code, body)
		} else {
			if err := json.Unmarshal(body, &sb); err != nil {
				t.Fatal(err)
			}
		}
		if sb.Run == nil || sb.Run.State != proto.RunRunning {
			t.Fatalf("%+v", sb.Run)
		}
		return sb
	}
	ended := func(id string) (sb proto.Sandbox) {
		t.Helper()
		waitFor(t, 10*time.Second, "the end of the command", func() bool {
			got, code := getSandbox(c, id)
			sb = got
			return code == 200 && got.Run.State != proto.RunRunning && got.PauseReason == proto.PausedByExit
		})
		return sb
	}

	// It fails, and somebody looks into it.
	sb := ended(run(proto.RunRequest{Shell: `read s; test "$s" = ` + "find-what-the-command-re''ad && echo it came; exit 9", Stdin: secret + "\n", OnExit: &proto.RunOnExit{DeleteAfterSec: 30}}).ID)
	if sb.Run.State != proto.RunExited || *sb.Run.ExitCode != 9 || sb.State != proto.StatePaused || sb.ExpiresAt == nil || !sb.ExpiresAt.Equal(sb.Run.ExitedAt.Add(30*time.Second)) {
		t.Fatalf("%+v %+v", sb, sb.Run)
	}
	if code := c.do("PATCH", "/v1/sandboxes/"+sb.ID, map[string]int{"timeout_sec": 3600}, nil); code != 200 {
		t.Fatal(code)
	}
	if res, err := c.sandbox(sb.ID).Exec(t.Context(), proto.ExecRequest{Shell: "echo awake"}); err != nil || res.Stdout != "awake\n" {
		t.Fatalf("%+v %v", res, err)
	}
	if code, log := c.doBody("GET", fmt.Sprintf("/v1/sandboxes/%s/procs/%d/log", sb.ID, sb.Run.PID), nil); code != 200 || string(log) != "it came\n" {
		t.Errorf("%d %q", code, log)
	}
	var hist []proto.ExecRecord
	if code := c.do("GET", "/v1/sandboxes/"+sb.ID+"/history", nil, &hist); code != 200 || len(hist) != 2 || !strings.HasPrefix(hist[1].Shell, "read s") || hist[1].By == nil {
		t.Errorf("%d %+v", code, hist)
	}

	// One that nobody looks into goes at once.
	gone := run(proto.RunRequest{Cmd: []string{"true"}, OnExit: &proto.RunOnExit{}})
	waitFor(t, 10*time.Second, "the end of the sandbox", func() bool { _, code := getSandbox(c, gone.ID); return code == 404 })
	var page proto.EventPage
	var told []string
	waitFor(t, 5*time.Second, "its last event", func() bool {
		admin.do("GET", "/admin/v1/events", nil, &page)
		told = nil
		for _, ev := range page.Events {
			if ev.Data.SandboxID == gone.ID && (ev.Type == proto.EventSandboxExited || ev.Type == proto.EventSandboxDeleted) {
				told = append(told, ev.Type+" "+ev.Data.Reason)
			}
		}
		return len(told) == 2
	})
	if strings.Join(told, ",") != "sandbox.exited ,sandbox.deleted exited" {
		t.Errorf("%q", told)
	}

	if code, body := c.doBody("POST", "/v1/sandboxes", proto.CreateSandboxRequest{Run: &proto.RunRequest{Cmd: []string{"/no/such/program"}, Stdin: secret}}); code != 422 || !strings.Contains(string(body), proto.CodeRunFailed) {
		t.Errorf("%d %s", code, body)
	}

	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if b, _ := os.ReadFile(path); strings.Contains(string(b), secret) {
			t.Errorf("what the command read is in %s", path)
		}
		return nil
	})
}

func getSandbox(c *api, id string) (sb proto.Sandbox, code int) {
	code = c.do("GET", "/v1/sandboxes/"+id, nil, &sb)
	return sb, code
}

// The replica that the node tells isn't the one that made the sandbox.
func TestRunWithTwoGateways(t *testing.T) {
	env := startHA(t, haOpts{})
	go env.node.Run(env.ctx)
	var sbs []proto.Sandbox
	for i := range 4 {
		c := []*api{env.apiA, env.apiB}[i%2]
		var sb proto.Sandbox
		if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{Run: &proto.RunRequest{Shell: "exit 3", OnExit: &proto.RunOnExit{DeleteAfterSec: 1 + 59*(i/2)}}}, &sb); code != 201 {
			t.Fatal(code)
		}
		sbs = append(sbs, sb)
	}
	for i, sb := range sbs {
		waitFor(t, 15*time.Second, "the end", func() bool {
			got, code := getSandbox(env.apiB, sb.ID)
			if i < 2 {
				return code == 404
			}
			return code == 200 && got.Run.State == proto.RunExited && *got.Run.ExitCode == 3
		})
	}
}

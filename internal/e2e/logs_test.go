package e2e

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// What a service printed before it crashed is there while its sandbox sleeps and
// after it was deleted, and asking for it wakes nothing.
func TestLogsOutliveTheSandbox(t *testing.T) {
	_, c := start(t, app.Config{IdleTimeout: 500 * time.Millisecond, HibernateAfter: 100 * time.Millisecond, TickInterval: 25 * time.Millisecond,
		DataDir: t.TempDir(), SandboxLogMiB: 1, SandboxLogRetention: time.Hour})
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	path := "/v1/sandboxes/" + sb.ID
	run := func(shell string) {
		t.Helper()
		if res, err := c.sandbox(sb.ID).Exec(t.Context(), proto.ExecRequest{Shell: shell, Background: true}); err != nil || res.PID == 0 {
			t.Fatalf("exec: %+v %v", res, err)
		}
	}
	logs := func(query string) (text string, page proto.LogPage) {
		t.Helper()
		if code := c.do("GET", path+"/logs"+query, nil, &page); code != http.StatusOK {
			t.Fatalf("logs%s: %d", query, code)
		}
		for _, e := range page.Entries {
			text += e.Text
		}
		return text, page
	}
	run("echo listening; echo 'panic: no database' >&2; exit 2")
	waitState(t, c, sb.ID, proto.StateHibernated, 15*time.Second)
	const crash = "listening\npanic: no database\n"
	text, page := logs("")
	if text != crash || page.Ended {
		t.Errorf("hibernated: %q %+v", text, page)
	}
	time.Sleep(100 * time.Millisecond) // a wake would show
	var now proto.Sandbox
	if c.do("GET", path, nil, &now); now.State != proto.StateHibernated {
		t.Errorf("it is %s after a look at its logs", now.State)
	}

	// Awake again it goes on where it was, without the old output.
	run("echo again; sleep 60")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if text, _ = logs("?after=" + page.Cursor); strings.Contains(text, "again") || time.Now().After(deadline) {
			break
		}
	}
	if text != "again\n" {
		t.Errorf("after the wake: %q", text)
	}
	if code := c.do("DELETE", path, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if text, page = logs("?after=0"); text != crash+"again\n" || !page.Ended {
		t.Errorf("deleted: %q %+v", text, page)
	}
}

// A fork has a log of its own.
func TestLogsOfAFork(t *testing.T) {
	_, c := start(t, app.Config{DataDir: t.TempDir(), SandboxLogMiB: 1, SandboxLogRetention: time.Hour})
	var sb, fork proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	if _, err := c.sandbox(sb.ID).Exec(t.Context(), proto.ExecRequest{Shell: "echo source", Background: true}); err != nil {
		t.Fatal(err)
	}
	if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/fork", proto.ForkRequest{}, &fork); code != http.StatusCreated {
		t.Fatalf("fork: %d", code)
	}
	if _, err := c.sandbox(fork.ID).Exec(t.Context(), proto.ExecRequest{Shell: "echo fork", Background: true}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{sb.ID: "source\n", fork.ID: "fork\n"} {
		got := ""
		for deadline := time.Now().Add(10 * time.Second); got == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			var page proto.LogPage
			c.do("GET", "/v1/sandboxes/"+id+"/logs?after=0", nil, &page)
			for _, e := range page.Entries {
				got += e.Text
			}
		}
		if got != want {
			t.Errorf("%s: %q, want %q", id, got, want)
		}
	}
}

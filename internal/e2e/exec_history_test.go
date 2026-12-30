package e2e

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// What ran, over REST and MCP, is there while the sandbox sleeps, and asking for
// it doesn't wake it: neither one that was idle nor one that its client paused.
func TestExecHistoryOfASleepingSandbox(t *testing.T) {
	_, c := start(t, app.Config{IdleTimeout: 300 * time.Millisecond, HibernateAfter: 100 * time.Millisecond, TickInterval: 25 * time.Millisecond})
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	path := "/v1/sandboxes/" + sb.ID
	if res, err := c.sandbox(sb.ID).Exec(t.Context(), proto.ExecRequest{Shell: "echo out; echo err >&2; exit 4"}); err != nil || res.ExitCode != 4 {
		t.Fatalf("exec: %+v %v", res, err)
	}
	c.mcp(sb.ID, "tools/call", map[string]any{"name": "exec", "arguments": map[string]any{"command": "echo from an agent"}})

	check := func(state string) {
		t.Helper()
		waitState(t, c, sb.ID, state, 10*time.Second)
		var list []proto.ExecRecord
		if code := c.do("GET", path+"/history", nil, &list); code != http.StatusOK || len(list) != 2 {
			t.Fatalf("%s: %d %+v", state, code, list)
		}
		if list[0].Shell != "echo from an agent" || list[1].ExitCode == nil || *list[1].ExitCode != 4 {
			t.Errorf("%s: %+v", state, list)
		}
		// Also after they were in the file of a hibernated sandbox.
		agent, person := list[0].By, list[1].By
		if agent == nil || person == nil || agent.KeyID == "" || agent.KeyID != person.KeyID || agent.Client == nil || agent.Client.Kind != proto.ClientMCP ||
			person.Client == nil || person.Client.Kind != proto.ClientOther {
			t.Errorf("%s: by %+v and %+v", state, agent, person)
		}
		var out proto.ExecOutput
		if code := c.do("GET", path+"/history/"+list[1].ID+"/output", nil, &out); code != http.StatusOK || out.Stdout != "out\n" || out.Stderr != "err\n" {
			t.Errorf("%s: %d %+v", state, code, out)
		}
		time.Sleep(100 * time.Millisecond) // a wake would show
		var now proto.Sandbox
		if c.do("GET", path, nil, &now); now.State != state {
			t.Errorf("it was %s, and is %s after a look at its history", state, now.State)
		}
	}
	check(proto.StateHibernated)
	for _, op := range []string{"/resume", "/pause"} {
		if code := c.do("POST", path+op, nil, nil); code != http.StatusOK {
			t.Fatalf("%s: %d", op, code)
		}
	}
	check(proto.StateHibernated)
	if code := c.do("GET", path+"/history/ex_none/output", nil, nil); code != http.StatusNotFound {
		t.Errorf("unknown exec: %d", code)
	}
	if code := c.do("DELETE", path, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if code := c.do("GET", path+"/history", nil, nil); code != http.StatusNotFound {
		t.Errorf("after a delete: %d", code)
	}
}

// The tools of an agent get only the ends of a long output from the guest. The
// history has the end of it as if it had been all.
func TestExecHistoryOfALongOutput(t *testing.T) {
	_, c := start(t, app.Config{})
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	path := "/v1/sandboxes/" + sb.ID + "/history"
	for _, size := range []int{100, 30_000, 32 << 10, 36 << 10, 40_000, 1_000_000, 9_000_000} {
		command := fmt.Sprintf(`yes 'é and more' | head -c %d; yes "$(printf 'a\377b')" | head -c %d >&2`, size, size/3)
		if _, err := c.sandbox(sb.ID).Exec(t.Context(), proto.ExecRequest{Shell: command, WaitMs: 30_000}); err != nil {
			t.Fatal(err)
		}
		c.mcp(sb.ID, "tools/call", map[string]any{"name": "exec", "arguments": map[string]any{"command": command}})
		var list []proto.ExecRecord
		if code := c.do("GET", path, nil, &list); code != http.StatusOK || len(list) < 2 {
			t.Fatalf("%d %+v", code, list)
		}
		var mcp, rest proto.ExecOutput
		c.do("GET", path+"/"+list[0].ID+"/output", nil, &mcp)
		c.do("GET", path+"/"+list[1].ID+"/output", nil, &rest)
		if rest.Stdout == "" || mcp.Stdout != rest.Stdout || mcp.Stderr != rest.Stderr || mcp.Truncated != rest.Truncated {
			t.Errorf("%d bytes: the history has %d and %d bytes, truncated %v; want %d and %d, %v", size,
				len(mcp.Stdout), len(mcp.Stderr), mcp.Truncated, len(rest.Stdout), len(rest.Stderr), rest.Truncated)
		}
	}
}

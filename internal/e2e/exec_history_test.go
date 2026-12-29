package e2e

import (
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

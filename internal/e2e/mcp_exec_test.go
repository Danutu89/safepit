package e2e

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// An agent whose command could not start must be told why; the reason was
// dropped, and in background it even read "started in background, pid 0".
func TestMCPExecReportsStartFailure(t *testing.T) {
	_, c := start(t, app.Config{})
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	for _, bg := range []bool{false, true} {
		text := toolText(c.mcp(sb.ID, "tools/call", map[string]any{"name": "exec", "arguments": map[string]any{
			"command": "echo hi", "cwd": "/no/such/dir", "background": bg,
		}}))
		if !strings.Contains(text, "no such file or directory") || strings.Contains(text, "started in background") {
			t.Errorf("background=%v: %q does not say why the command failed", bg, text)
		}
	}
}

// The output an agent reads is not all of it, and the tool says so.
func TestMCPExecSaysWhenOutputIsCut(t *testing.T) {
	_, c := start(t, app.Config{})
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	for bytes, want := range map[string]bool{"100": false, "9000000": true} {
		text := toolText(c.mcp(sb.ID, "tools/call", map[string]any{"name": "exec", "arguments": map[string]any{
			"command": "head -c " + bytes + " /dev/zero | tr '\\0' x",
		}}))
		head, _, _ := strings.Cut(text, "--- stdout ---")
		if strings.Contains(head, "output truncated") != want {
			t.Errorf("%s bytes: the answer starts with %q", bytes, head)
		}
	}
}

// The limit is the guest's; its answer must survive the way back while the
// body is still being sent.
func TestExecBodyOverTheLimitAnswers413(t *testing.T) {
	_, c := start(t, app.Config{})
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	_, err := c.sandbox(sb.ID).Exec(t.Context(), proto.ExecRequest{Shell: "cat", Stdin: strings.Repeat("x", 4<<20)})
	if err == nil || !strings.Contains(err.Error(), "1 MiB") {
		t.Errorf("%v, want the 413 and the limit", err)
	}
}

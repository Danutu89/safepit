package guest

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func templateGuest(t *testing.T, locked bool) (c *Client, hooks, out string) {
	t.Helper()
	root := t.TempDir()
	hooks = filepath.Join(root, "etc", "safepit", "template.d")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	_, c, _ = newHookGuest(t, Config{Root: root, Locked: locked})
	return c, hooks, filepath.Join(root, "out")
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// They run in order before the snapshot and once, also when a copy of the VM is
// prepared again, and never in a sandbox.
func TestTemplateHooks(t *testing.T) {
	c, hooks, out := templateGuest(t, true)
	// What the first leaves behind keeps its output open, and must not hold it up.
	writeHook(t, hooks, "20-second", "echo second >> "+out+"\n", 0o755)
	writeHook(t, hooks, "10-first", "echo \"first $BASE_ONLY $SAFEPIT_SANDBOX_ID\" >> "+out+"\nsleep 3 &\n", 0o755)
	writeHook(t, hooks, "30-not-a-hook", "echo no >> "+out+"\n", 0o644)
	from := time.Now()
	for range 2 {
		if err := c.PrepareTemplate(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(from); took > 2*time.Second {
		t.Errorf("it waited %s for what a hook started", took)
	}
	if got := read(t, out); got != "first base-value \nsecond\n" {
		t.Errorf("%q", got)
	}
	if err := c.Identify(t.Context(), proto.IdentityRequest{Hostname: "sb1", UnixNano: 1, Entropy: bytes.Repeat([]byte{1}, 32)}); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, c.PrepareTemplate(t.Context()), http.StatusConflict)
	if got := read(t, out); strings.Count(got, "first") != 1 {
		t.Errorf("again: %q", got)
	}
}

// A sandbox that booted has nobody who asks for them.
func TestTemplateHooksNeedATemplate(t *testing.T) {
	c, hooks, out := templateGuest(t, false)
	writeHook(t, hooks, "10-first", "echo first >> "+out+"\n", 0o755)
	wantStatus(t, c.PrepareTemplate(t.Context()), http.StatusConflict)
	if err := c.SetEnv(t.Context(), map[string]string{"SAFEPIT_SANDBOX_ID": "sb1"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, out); got != "" {
		t.Errorf("%q", got)
	}
}

// Without what the template promises there is no snapshot: the node boots the
// sandbox, and says why.
func TestTemplateHookFails(t *testing.T) {
	c, hooks, out := templateGuest(t, true)
	writeHook(t, hooks, "10-first", "echo no such daemon >&2\nexit 3\n", 0o755)
	writeHook(t, hooks, "20-second", "echo second >> "+out+"\n", 0o755)
	if err := c.PrepareTemplate(t.Context()); err == nil || !strings.Contains(err.Error(), "10-first") || !strings.Contains(err.Error(), "no such daemon") {
		t.Errorf("%v", err)
	}
	if got := read(t, out); got != "" {
		t.Errorf("the next one ran: %q", got)
	}
}

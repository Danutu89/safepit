package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// The kernel answers "no such file" for the command when it is the working
// directory that is missing.
func TestExecNamesTheMissingWorkdir(t *testing.T) {
	s, c := newTestGuest(t)
	for _, bg := range []bool{false, true} {
		res, err := c.Exec(context.Background(), proto.ExecRequest{Shell: "true", Cwd: "/no/such/dir", Background: bg})
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode != -1 || !strings.Contains(res.Error, "/no/such/dir: no such file or directory") ||
			strings.Contains(res.Error, "/bin/sh") || strings.Contains(res.Error, s.cfg.Root) {
			t.Errorf("background=%v: %+v", bg, res)
		}
	}
}

func TestExecBodyOverTheLimit(t *testing.T) {
	s, _ := newTestGuest(t)
	body, _ := json.Marshal(proto.ExecRequest{Shell: "cat", Stdin: strings.Repeat("x", 1<<20)})
	w := httptest.NewRecorder()
	s.ControlHandler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/exec", bytes.NewReader(body)))
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "1 MiB") {
		t.Errorf("%d %s, want 413 and the limit", w.Code, w.Body)
	}
}

// "Practically no timeout" must not wrap around to a moment in the past.
func TestExecHugeTimeout(t *testing.T) {
	_, c := newTestGuest(t)
	for _, ms := range []int{math.MaxInt, math.MaxInt64/1_000_000 + 1} {
		res, err := c.Exec(context.Background(), proto.ExecRequest{Shell: "echo ok", TimeoutMs: ms})
		if err != nil || res.TimedOut || res.Stdout != "ok\n" {
			t.Errorf("timeout_ms %d: %+v %v", ms, res, err)
		}
	}
}

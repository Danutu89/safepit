package node

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

var noStart = proto.NodeGuard{NoStart: &proto.StartsBlocked{Code: "card_required", Message: "Add a card.", URL: "https://example.com/card"}}

// What runs goes on while its owner may start nothing. What sleeps stays asleep,
// also in the next process of the node, until that is over.
func TestNoStart(t *testing.T) {
	disk := newHostDisk(t)
	n, _, _ := disk.start(t, Config{})
	ctx := t.Context()
	for _, id := range []string{"runs", "sleeps", "gone"} {
		createWithSecrets(t, n, id)
		if _, err := n.SetGuard(ctx, id, noStart); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.Destroy(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(n.guardPath("gone")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a deleted sandbox left what held for it: %v", err)
	}
	if _, err := n.acquire(ctx, "runs"); err != nil {
		t.Fatalf("a call to one that runs: %v", err)
	}
	e, _ := n.get("sleeps")
	e.op.Lock()
	err := n.pauseLocked(ctx, e)
	e.setPausedBy(proto.PausedByIdle)
	e.op.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	refused := func(n *Node, id string) {
		t.Helper()
		for what, try := range map[string]func() error{
			"a call":    func() error { _, err := n.acquire(ctx, id); return err },
			"a resume":  func() error { _, err := n.Resume(ctx, id); return err },
			"a wake":    func() error { _, err := n.WakeAhead(ctx, id, true); return err },
			"a rebuild": func() error { _, err := n.Rebuild(id, proto.RebuildRequest{}); return err },
			"a restore": func() error { _, err := n.RestoreInPlace(ctx, id, "snap"); return err },
		} {
			var no *noStartError
			if err := try(); !errors.As(err, &no) || no.why != *noStart.NoStart {
				t.Errorf("%s of %s: %v", what, id, err)
			}
		}
		if s, err := n.Get(id); err != nil || s.State == proto.StateRunning {
			t.Errorf("%s: %+v (%v)", id, s, err)
		}
	}
	refused(n, "sleeps")

	h := n.Handler()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "http://node/internal/v1/sandboxes/sleeps/"+path, nil))
		return rec
	}
	if rec := get("guest/v1/status"); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"card_required","url":"https://example.com/card","starts_blocked":true`) {
		t.Errorf("for the owner: %d %s", rec.Code, rec.Body)
	}
	if rec := get("preview/80/"); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "card") {
		t.Errorf("for whoever opens a preview: %d %s", rec.Code, rec.Body)
	}

	n.reap(ctx) // hibernates it
	refused(n, "sleeps")

	// The next process.
	n, _, log := disk.crashed(t).start(t, Config{})
	if strings.Contains(log, "level=ERROR") {
		t.Errorf("log: %s", log)
	}
	refused(n, "sleeps")
	for _, s := range n.List() {
		if _, err := n.SetGuard(ctx, s.ID, proto.NodeGuard{}); err != nil {
			t.Fatal(err)
		}
		if _, err := n.acquire(ctx, s.ID); err != nil {
			t.Errorf("a call to %s once it may start: %v", s.ID, err)
		}
		if _, err := os.Stat(n.guardPath(s.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: a file that says nothing: %v", s.ID, err)
		}
	}
}

// A file that can't be read costs no sandbox, and one of nobody goes away.
func TestGuardFiles(t *testing.T) {
	disk := newHostDisk(t)
	n, _, _ := disk.start(t, Config{})
	createWithSecrets(t, n, "s1")
	if _, err := n.SetGuard(t.Context(), "s1", noStart); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Pause(t.Context(), "s1"); err != nil {
		t.Fatal(err)
	}
	n.reap(t.Context())
	for id, text := range map[string]string{"s1": "{", "lost": `{"no_start":{"code":"x"}}`} {
		if err := os.WriteFile(n.guardPath(id), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	n, _, log := disk.crashed(t).start(t, Config{})
	if _, err := os.Stat(n.guardPath("lost")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file of a lost sandbox: %v", err)
	}
	if !strings.Contains(log, "what holds for a sandbox can't be read") {
		t.Errorf("log: %s", log)
	}
	if _, err := n.Resume(t.Context(), "s1"); err != nil {
		t.Errorf("a sandbox with a broken file: %v", err)
	}
}

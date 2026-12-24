package node

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/proto"
)

func codexAuth(token string, at time.Time) proto.AuthBundle {
	return proto.AuthBundle{Agent: "codex", Files: map[string]proto.AuthFile{"auth.json": {Data: []byte(`{"t":"` + token + `"}`), ModTime: at}}}
}

func createWithAuth(t *testing.T, n *Node, id string) {
	t.Helper()
	ns, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: id, Template: "base", Auth: []proto.AuthBundle{codexAuth("one", time.Unix(1e9, 0)), {Agent: "claude"}}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"claude", "codex"}; !reflect.DeepEqual(ns.AgentAuth, want) {
		t.Errorf("agent_auth = %v, want %v", ns.AgentAuth, want)
	}
}

// guestAuth is the codex session file as a command in the sandbox sees it.
func guestAuth(rt *hookRuntime, id string) string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	b, _ := os.ReadFile(filepath.Join(rt.guests[id].dir, "root/.codex/auth.json"))
	return string(b)
}

func renew(t *testing.T, rt *hookRuntime, id, token string) {
	t.Helper()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if err := os.WriteFile(filepath.Join(rt.guests[id].dir, "root/.codex/auth.json"), []byte(`{"t":"`+token+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func nodeAuth(t *testing.T, n *Node, id string) string {
	t.Helper()
	b, err := n.Auth(t.Context(), id, "codex")
	if err != nil {
		t.Fatal(err)
	}
	return string(b.Files["auth.json"].Data)
}

// A session renewed in the sandbox is in no snapshot, is there again when the
// sandbox wakes up, even in another process, and is on the disk only encrypted.
func TestAuthIsNeverInASnapshot(t *testing.T) {
	d := newHostDisk(t)
	n, rt, _ := d.start(t, Config{})
	createWithAuth(t, n, "sb1")
	if !rt.spec("sb1").AgentAuth {
		t.Error("the runtime was not told")
	}
	if got := guestAuth(rt, "sb1"); got != `{"t":"one"}` {
		t.Fatalf("the guest has %q", got)
	}
	renew(t, rt, "sb1", "two")
	last := n.List()[0].LastActive
	if got := nodeAuth(t, n, "sb1"); got != `{"t":"two"}` {
		t.Errorf("read back %q", got)
	}
	if now := n.List()[0].LastActive; !now.Equal(last) {
		t.Error("reading a session counts as activity")
	}
	rt.onSnapshot = func(context.Context, string, string) error {
		if got := guestAuth(rt, "sb1"); got != "" {
			t.Errorf("at the snapshot the guest has %q", got)
		}
		return nil
	}
	hibernate(t, n, "sb1")
	if got := nodeAuth(t, n, "sb1"); got != `{"t":"two"}` {
		t.Errorf("hibernated: %q", got)
	}
	if n.List()[0].State != proto.StateHibernated {
		t.Error("reading a session woke the sandbox up")
	}
	b, err := os.ReadFile(d.record("sb1"))
	if err != nil || bytes.Contains(b, []byte("auth.json")) {
		t.Errorf("the record is not encrypted (%v)", err)
	}

	d = d.crashed(t)
	n2, rt2, _ := d.start(t, Config{})
	if got := nodeAuth(t, n2, "sb1"); got != `{"t":"two"}` {
		t.Errorf("after a restart: %q", got)
	}
	if _, err := n2.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := guestAuth(rt2, "sb1"); got != `{"t":"two"}` || !rt2.spec("sb1").AgentAuth {
		t.Errorf("woken up with %q", got)
	}
}

func TestPauseWithAuth(t *testing.T) {
	for _, hibernates := range []bool{true, false} {
		n, rt := newHookNode(t, Config{})
		if hibernates {
			n.cfg.HibernateAfter = time.Hour
		}
		createWithAuth(t, n, "sb1")
		renew(t, rt, "sb1", "two")
		rt.onPause = func(context.Context, string) error { return errors.New("no") }
		if _, err := n.Pause(t.Context(), "sb1"); err == nil {
			t.Fatal("paused")
		}
		if got := guestAuth(rt, "sb1"); got != `{"t":"two"}` {
			t.Errorf("after a failed pause: %q", got)
		}
		rt.onPause = nil
		if _, err := n.Pause(t.Context(), "sb1"); err != nil {
			t.Fatal(err)
		}
		if got := guestAuth(rt, "sb1"); (got == "") != hibernates {
			t.Errorf("hibernates %v: paused with %q", hibernates, got)
		}
		if got := nodeAuth(t, n, "sb1"); got != `{"t":"two"}` {
			t.Errorf("paused: %q", got)
		}
		if hibernates { // it ran a little longer than thought
			renew(t, rt, "sb1", "three")
		}
		if _, err := n.Resume(t.Context(), "sb1"); err != nil {
			t.Fatal(err)
		}
		want := `{"t":"two"}`
		if hibernates {
			want = `{"t":"three"}`
		}
		if got := guestAuth(rt, "sb1"); got != want {
			t.Errorf("resumed with %q, want %q", got, want)
		}
	}
}

// What is not a session doesn't keep a sandbox awake for ever, and doesn't
// replace the last good one. A guest that doesn't answer does keep it.
func TestPauseWithABadSession(t *testing.T) {
	n, rt := newHookNode(t, Config{HibernateAfter: time.Hour})
	createWithAuth(t, n, "sb1")
	rt.mu.Lock()
	path := filepath.Join(rt.guests["sb1"].dir, "root/.codex/auth.json")
	rt.mu.Unlock()
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if got := nodeAuth(t, n, "sb1"); got != `{"t":"one"}` {
		t.Errorf("kept %q", got)
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.guests["sb1"].hs.Close()
	rt.mu.Unlock()
	if s, err := n.Pause(t.Context(), "sb1"); err == nil {
		t.Errorf("paused with the session in memory: %+v", s)
	}
}

func TestWipeAuth(t *testing.T) {
	for _, state := range []string{proto.StateRunning, proto.StatePaused, proto.StateHibernated} {
		t.Run(state, func(t *testing.T) {
			d := newHostDisk(t)
			n, rt, _ := d.start(t, Config{})
			createWithAuth(t, n, "sb1")
			switch state {
			case proto.StatePaused:
				n.cfg.HibernateAfter = 0 // the guest keeps it
				if _, err := n.Pause(t.Context(), "sb1"); err != nil {
					t.Fatal(err)
				}
			case proto.StateHibernated:
				hibernate(t, n, "sb1")
			}
			if err := n.WipeAuth(t.Context(), "sb1", "codex"); err != nil {
				t.Fatal(err)
			}
			if state == proto.StateHibernated {
				d = d.crashed(t)
				n, rt, _ = d.start(t, Config{})
			}
			if got := nodeAuth(t, n, "sb1"); got != "" {
				t.Errorf("the node has %q", got)
			}
			if _, err := n.Resume(t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if got := guestAuth(rt, "sb1"); got != "" {
				t.Errorf("the guest has %q", got)
			}
		})
	}
}

func TestAuthRefusals(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	for name, auth := range map[string][]proto.AuthBundle{
		"file":  {{Agent: "codex", Files: map[string]proto.AuthFile{"../x": {}}}},
		"agent": {{Agent: "nope"}},
		"twice": {{Agent: "codex"}, {Agent: "codex"}},
	} {
		if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb0", Auth: auth}); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
	// A guest that can't keep them fails the create, and nothing is left.
	rt.onCreate = nil
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb0", Env: map[string]string{"HOME": "/elsewhere"}, Auth: []proto.AuthBundle{codexAuth("x", time.Now())}}); err == nil {
		t.Error("no place for the session: passed")
	}
	if n.Count() != 0 || rt.isLive("sb0") {
		t.Errorf("%d sandboxes left", n.Count())
	}

	createWithAuth(t, n, "sb1")
	mustCreate(t, n, "plain")
	if _, err := n.Fork(t.Context(), "sb1", "sb2"); !errors.Is(err, errForkWithAuth) {
		t.Errorf("fork: %v", err)
	}
	if _, err := n.SnapshotForFork(t.Context(), "sb1", "sb2"); !errors.Is(err, errForkWithAuth) {
		t.Errorf("snapshot for a fork: %v", err)
	}

	h := n.Handler()
	call := func(method, path string) (int, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/internal/v1/sandboxes/"+path, nil))
		return w.Code, w.Body.String()
	}
	for _, c := range []struct {
		method, path string
		code         int
	}{
		{"GET", "sb1/auth/codex", 200}, {"GET", "sb1/auth/agy", 404}, {"GET", "plain/auth/codex", 404},
		{"GET", "none/auth/codex", 404}, {"DELETE", "plain/auth/codex", 404},
		{"DELETE", "sb1/auth/codex", http.StatusNoContent},
	} {
		if code, body := call(c.method, c.path); code != c.code {
			t.Errorf("%s %s: %d %s, want %d", c.method, c.path, code, body, c.code)
		}
	}
	renew(t, rt, "sb1", strings.Repeat("x", authbundle.MaxFile))
	if code, body := call("GET", "sb1/auth/codex"); code != 422 || len(body) > 200 {
		t.Errorf("not a session: %d, %d bytes", code, len(body))
	}
}

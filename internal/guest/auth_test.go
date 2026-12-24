package guest

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/proto"
)

// authGuest is a guest like the local runtime's, with HOME in its root.
func authGuest(t *testing.T) (*Server, *Client, string) {
	t.Helper()
	s, c := newTestGuest(t)
	s.mergeEnv(map[string]string{"HOME": s.cfg.Root})
	return s, c, s.cfg.Root
}

func bundle(agent, name, data string, at time.Time) proto.AuthBundle {
	return proto.AuthBundle{Agent: agent, Files: map[string]proto.AuthFile{name: {Data: []byte(data), ModTime: at}}}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantCode(t *testing.T, err error, code int) {
	t.Helper()
	var se *StatusError
	if !errors.As(err, &se) || se.Code != code {
		t.Errorf("err = %v, want %d", err, code)
	}
}

// onDisk lists the regular files under root that have text in them.
func onDisk(t *testing.T, root, text string) (found []string) {
	t.Helper()
	ok(t, filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		if strings.Contains(string(b), text) {
			found = append(found, p)
		}
		return err
	}))
	return found
}

func TestAuthBundle(t *testing.T) {
	at := time.Unix(1700000000, 0)
	for _, name := range authbundle.Names() {
		t.Run(name, func(t *testing.T) {
			s, c, root := authGuest(t)
			ctx := context.Background()
			a, _ := authbundle.Get(name)
			file, place := a.Files[0], filepath.Join(root, a.Dir)
			ok(t, os.MkdirAll(filepath.Join(place, "sub"), 0o755))
			ok(t, os.WriteFile(filepath.Join(place, "settings"), []byte("mine"), 0o644))

			_, err := c.GetAuth(ctx, name)
			wantCode(t, err, http.StatusNotFound)
			ok(t, c.PutAuth(ctx, bundle(name, file, `{"t":"SECRET-1"}`, at)))
			ok(t, c.PutAuth(ctx, bundle(name, file, `{"t":"SECRET-1"}`, at))) // again: the same

			if b, _ := os.ReadFile(filepath.Join(place, "settings")); string(b) != "mine" {
				t.Errorf("what the directory had is gone: %q", b)
			}
			if b, _ := os.ReadFile(filepath.Join(place, file)); string(b) != `{"t":"SECRET-1"}` {
				t.Errorf("the agent reads %q", b)
			}
			st, err := os.Stat(filepath.Join(place, file))
			ok(t, err)
			if st.Mode().Perm() != 0o600 || !st.ModTime().Equal(at) {
				t.Errorf("mode %v, time %v", st.Mode(), st.ModTime())
			}

			// The agent renews it the way it does: a rename, or in place.
			next := filepath.Join(place, file)
			if !a.FileLinks {
				next += ".tmp"
			}
			ok(t, os.WriteFile(next, []byte(`{"t":"SECRET-2"}`), 0o600))
			ok(t, os.Rename(next, filepath.Join(place, file)))
			if a.FileLinks { // a rename onto itself is nothing
				ok(t, os.WriteFile(next, []byte(`{"t":"SECRET-2"}`), 0o600))
			}
			got, err := c.GetAuth(ctx, name)
			ok(t, err)
			if string(got.Files[file].Data) != `{"t":"SECRET-2"}` || !authbundle.ModTime(got).After(at) || len(got.Files) != 1 {
				t.Errorf("read back %+v", got)
			}
			if f := onDisk(t, root, "SECRET"); f != nil {
				t.Errorf("on the disk: %v", f)
			}

			ok(t, os.WriteFile(filepath.Join(s.authBase(), name, file+".lock"), []byte("SECRET"), 0o600))
			ok(t, c.DeleteAuth(ctx, name))
			if f := onDisk(t, s.cfg.StateDir, "SECRET"); f != nil {
				t.Errorf("after the wipe: %v", f)
			}
			got, err = c.GetAuth(ctx, name)
			if err != nil || len(got.Files) != 0 {
				t.Errorf("after the wipe: %+v, %v", got, err)
			}
			ok(t, c.PutAuth(ctx, proto.AuthBundle{Agent: name})) // room for a login
			ok(t, os.WriteFile(filepath.Join(place, file), []byte(`{}`), 0o600))
			if got, err = c.GetAuth(ctx, name); err != nil || len(got.Files) != 1 {
				t.Errorf("after a login: %+v, %v", got, err)
			}
		})
	}
}

// A sandbox that wakes up elsewhere has the links, but not what they lead to.
func TestAuthBundleOverLostMemory(t *testing.T) {
	s, c, root := authGuest(t)
	at := time.Unix(1700000000, 0)
	ok(t, c.PutAuth(t.Context(), bundle("claude", ".credentials.json", `{}`, at)))
	ok(t, os.WriteFile(filepath.Join(root, ".claude/projects/p"), []byte("chat"), 0o600))
	ok(t, os.RemoveAll(s.authBase()))
	s.cfg.StateDir = t.TempDir()
	ok(t, c.PutAuth(t.Context(), bundle("claude", ".credentials.json", `{"n":2}`, at)))
	for name, want := range map[string]string{".credentials.json": `{"n":2}`, "projects/p": "chat"} {
		if b, err := os.ReadFile(filepath.Join(root, ".claude", name)); string(b) != want {
			t.Errorf("%s = %q, %v", name, b, err)
		}
	}

	// The link was replaced by a directory: nothing of it is lost either.
	ok(t, os.Remove(filepath.Join(root, ".claude")))
	ok(t, os.Mkdir(filepath.Join(root, ".claude"), 0o755))
	ok(t, os.WriteFile(filepath.Join(root, ".claude/new"), []byte("new"), 0o600))
	ok(t, c.PutAuth(t.Context(), bundle("claude", ".credentials.json", `{"n":3}`, at)))
	for name, want := range map[string]string{".credentials.json": `{"n":3}`, "projects/p": "chat", "new": "new"} {
		if b, err := os.ReadFile(filepath.Join(root, ".claude", name)); string(b) != want {
			t.Errorf("%s = %q, %v", name, b, err)
		}
	}
}

// Without a HOME of its own a sandbox on the developer's machine would change
// the developer's.
func TestAuthBundleKeepsOutOfTheRealHome(t *testing.T) {
	s, c := newTestGuest(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	b := bundle("claude", ".credentials.json", `{}`, time.Now())
	if err := c.PutAuth(t.Context(), b); err == nil {
		t.Error("no HOME: passed")
	}
	for _, h := range []string{home, "relative", s.cfg.Root + "/../x"} {
		s.mergeEnv(map[string]string{"HOME": h})
		if err := c.PutAuth(t.Context(), b); err == nil {
			t.Errorf("HOME %s: passed", h)
		}
	}
	if l, _ := os.ReadDir(home); len(l) != 0 {
		t.Errorf("the real home has %v", l)
	}
}

func TestAuthBundleRefuses(t *testing.T) {
	_, c, root := authGuest(t)
	ctx := t.Context()
	wantCode(t, c.PutAuth(ctx, bundle("codex", "config.toml", "x", time.Now())), http.StatusBadRequest)
	wantCode(t, c.PutAuth(ctx, proto.AuthBundle{Agent: "../x"}), http.StatusBadRequest)
	wantCode(t, c.DeleteAuth(ctx, "../x"), http.StatusBadRequest)
	ok(t, c.DeleteAuth(ctx, "codex")) // nothing there

	// A link out of the sandbox, or half a file, is not a session.
	ok(t, c.PutAuth(ctx, proto.AuthBundle{Agent: "codex"}))
	out := filepath.Join(t.TempDir(), "host")
	ok(t, os.WriteFile(out, []byte(`"HOST"`), 0o600))
	ok(t, os.Symlink(out, filepath.Join(root, ".codex/auth.json")))
	_, err := c.GetAuth(ctx, "codex")
	wantCode(t, err, http.StatusUnprocessableEntity)
	ok(t, c.DeleteAuth(ctx, "codex"))
	if b, _ := os.ReadFile(out); string(b) != `"HOST"` {
		t.Errorf("the wipe followed the link: %q", b)
	}
	ok(t, os.WriteFile(filepath.Join(root, ".codex/auth.json"), []byte(`{"a":"SECR`), 0o600))
	_, err = c.GetAuth(ctx, "codex")
	wantCode(t, err, http.StatusUnprocessableEntity)
	if strings.Contains(err.Error(), "SECR") {
		t.Errorf("the error has the content: %v", err)
	}
}

func TestSetupTokenIsInTheEnvironment(t *testing.T) {
	_, c, _ := authGuest(t)
	run := func(env map[string]string) string {
		t.Helper()
		r, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "printf %s \"$CLAUDE_CODE_OAUTH_TOKEN\"", Env: env})
		ok(t, err)
		return r.Stdout
	}
	if got := run(nil); got != "" {
		t.Errorf("before: %q", got)
	}
	ok(t, c.PutAuth(t.Context(), bundle("claude", authbundle.SetupTokenFile, "tok\n", time.Now())))
	if got := run(nil); got != "tok" {
		t.Errorf("got %q", got)
	}
	if got := run(map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "own"}); got != "own" {
		t.Errorf("the one of the request lost: %q", got)
	}
	ok(t, c.DeleteAuth(t.Context(), "claude"))
	if got := run(nil); got != "" {
		t.Errorf("after the wipe: %q", got)
	}
}

// The gateway saves the sessions by itself: that must not keep a sandbox awake.
func TestAuthBundleIsNotActivity(t *testing.T) {
	s, c, _ := authGuest(t)
	before := s.Status().LastActivity
	ok(t, c.PutAuth(t.Context(), proto.AuthBundle{Agent: "codex"}))
	_, err := c.GetAuth(t.Context(), "codex")
	ok(t, err)
	if now := s.Status().LastActivity; !now.Equal(before) {
		t.Errorf("activity moved from %v to %v", before, now)
	}
}

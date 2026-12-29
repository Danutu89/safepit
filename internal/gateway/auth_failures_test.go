package gateway

import (
	"bytes"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// badAuthServer is newAuthServer on a store that fails when told.
func badAuthServer(t *testing.T) (*authServer, *badStore) {
	t.Helper()
	st := newBadStore()
	s := newTestServer(t, st, func(c *Config) {
		c.Logger, c.PolicyKey = slog.New(slog.NewTextHandler(io.Discard, nil)), testClusterSecret
	})
	node := &authNode{auth: map[string]proto.AuthBundle{}}
	node.egress, node.idle = map[string]*proto.EgressPolicy{}, map[string]proto.IdleLimits{}
	s.addNode(node)
	return &authServer{s, node, st, &bytes.Buffer{}}, st
}

// A sandbox whose session can't be lent isn't made, and the login stays free
// for the next one.
func TestSessionThatCannotBeLent(t *testing.T) {
	s, st := badAuthServer(t)
	s.login("a", "codex", "v1")
	made := s.node.created
	st.breaks("AcquireAuthLease", 1)
	s.wantFailure(503, "a", "POST", "/v1/sandboxes", with("codex"))
	st.mend()
	st.breaks("GetAuthProfile", 2) // the first one looks whether there is a login
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", with("codex")); rec.Code < 500 || containsAny(rec.Body.String(), "chaos") {
		t.Errorf("without the login: %d %s", rec.Code, rec.Body)
	}
	st.mend()
	st.only(t, "after the failures")
	if s.node.created != made {
		t.Error("the node was asked for a sandbox without its session")
	}
	id := s.make("a", with("codex"))
	if got := s.node.has(id, "codex"); got != "auth.json="+session("v1") {
		t.Errorf("once the store is back it has %s", got)
	}
}

// A login that is replaced while a sandbox starts: what was checked is not what
// it would get.
func TestLoginReplacedDuringACreate(t *testing.T) {
	s, st := badAuthServer(t)
	s.login("a", "claude", "v1")
	replaced := false
	st.on("GetAuthProfile", func(n int) error {
		if n == 2 && !replaced {
			replaced = true
			s.login("a", "claude", "v2")
		}
		return nil
	})
	s.want(409, "a", "POST", "/v1/sandboxes", with("claude"))
	st.mend()
	st.only(t, "refused")
	id := s.make("a", with("claude"))
	if got := s.node.has(id, "claude"); got != ".credentials.json="+session("v2") {
		t.Errorf("the next one has %s", got)
	}
}

// A sandbox is deleted even if what its agent renewed can't be stored, and what
// was stored before stays as it was.
func TestDeleteWithoutSavingTheSession(t *testing.T) {
	s, st := badAuthServer(t)
	s.login("a", "claude", "v1")
	id := s.make("a", with("claude"))
	s.node.write(id, "claude", session("v2"), time.Now())
	st.breaks("GetAuthProfile", 1)
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+id, "")
	st.mend()
	st.only(t, "deleted")
	if got := s.stored("a", "claude"); got != session("v1") {
		t.Errorf("stored: %s", got)
	}

	// The login was removed meanwhile: a renewal doesn't bring it back.
	id = s.make("a", with("claude"))
	s.node.write(id, "claude", session("v3"), time.Now())
	if err := st.Memory.DeleteAuthProfile(t.Context(), "a", "claude", true); err != nil {
		t.Fatal(err)
	}
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+id, "")
	if l := s.profiles("a"); len(l) != 0 {
		t.Errorf("the login is back: %+v", l)
	}
}

// A logout that isn't stored touches no sandbox.
func TestLogoutThatIsNotStored(t *testing.T) {
	s, st := badAuthServer(t)
	s.login("a", "claude", "v1")
	id := s.make("a", with("claude"))
	st.breaks("DeleteAuthProfile", 1)
	s.wantFailure(500, "a", "DELETE", "/v1/auth-profiles/claude", "")
	st.mend()
	if s.node.has(id, "claude") == "" {
		t.Error("the sandbox lost a session that is still a login")
	}
	if len(s.profiles("a")) != 1 {
		t.Error("the login is gone")
	}
}

// A logout that can't tell which sandboxes have the session changes nothing, so
// that a second one still finds the login and removes the session.
func TestLogoutThatCannotListTheSandboxes(t *testing.T) {
	s, st := badAuthServer(t)
	s.login("a", "claude", "v1")
	id := s.make("a", with("claude"))
	const logout = "/v1/auth-profiles/claude?force=true"
	st.breaks("ListSandboxes", 1)
	if rec := s.call(t.Context(), "a", "DELETE", logout, ""); rec.Code < 500 {
		t.Errorf("without the list: %d %s", rec.Code, rec.Body)
	}
	st.mend()
	if len(s.profiles("a")) != 1 {
		t.Error("the login is gone, and its session is still in the sandbox")
	}
	s.want(200, "a", "DELETE", logout, "")
	if got := s.node.has(id, "claude"); got != "" {
		t.Errorf("after the second logout the sandbox has %s", got)
	}
}

// When the list fails only once the login is gone, the sandboxes known from
// before still lose the session.
func TestLogoutThatCannotListAgain(t *testing.T) {
	s, st := badAuthServer(t)
	s.login("a", "claude", "v1")
	id := s.make("a", with("claude"))
	st.breaks("ListSandboxes", 2)
	s.want(200, "a", "DELETE", "/v1/auth-profiles/claude?force=true", "")
	if got := s.node.has(id, "claude"); got != "" {
		t.Errorf("the sandbox still has %s", got)
	}
}

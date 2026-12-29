package gateway

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *testServer) suspend(owner string) proto.Owner {
	s.t.Helper()
	return admIn[proto.Owner](s, 200, "PUT", "/admin/v1/owners/"+owner+"/suspension", `{"reason":"Contact support."}`)
}

func (s *testServer) suspensionOf(owner string) *proto.Suspension {
	s.t.Helper()
	return admIn[proto.Owner](s, 200, "GET", "/admin/v1/owners/"+owner, "").Suspension
}

func (s *testServer) applied(owner string) {
	s.t.Helper()
	until(s.t, "every sandbox of "+owner+" asleep", func() bool { return s.suspensionOf(owner).State == proto.SuspensionApplied })
}

// Every route of the API is closed to the keys of a suspended owner, and those
// that need a running sandbox to the admin token too.
func TestSuspendedOwnerOpensNothing(t *testing.T) {
	s, _ := ownerServer(t, store.NewMemory(), false, nil)
	s.addKey("limited", &proto.KeyPolicy{}, "")
	id, other := s.make("a", `{}`), s.make("b", `{}`)
	s.addKey("bound", nil, id)
	if o := s.suspend("a"); o.Suspension == nil || o.Suspension.Reason != "Contact support." {
		t.Fatalf("%+v", o)
	}
	for _, route := range registeredRoutes(t) {
		method, path, _ := strings.Cut(route, " ")
		if !strings.HasPrefix(path, "/v1/") && !strings.HasPrefix(path, "/mcp") || path == noRoute {
			continue
		}
		at := strings.ReplaceAll(pathParam.ReplaceAllString(path, "x"), "/sandboxes/x", "/sandboxes/"+id)
		at = strings.ReplaceAll(at, "/mcp/x", "/mcp/"+id)
		for _, key := range []string{"a", "limited", "bound"} {
			if key != "bound" && route == "GET /v1/me" || (key == "bound") != strings.HasPrefix(path, "/mcp/") {
				continue
			}
			rec := s.call(t.Context(), key, method, at, "{}")
			if rec.Code != 403 || !strings.Contains(rec.Body.String(), proto.CodeOwnerSuspended) || !strings.Contains(rec.Body.String(), "Contact support.") {
				t.Errorf("%s as %s: %d %s", route, key, rec.Code, rec.Body)
			}
		}
		if route == "DELETE /v1/sandboxes/{id}" {
			continue // below: the others need it
		}
		rec := s.adm(method, at, "{}", proto.HeaderOwner+": a")
		if closed := strings.Contains(rec.Body.String(), proto.CodeOwnerSuspended); closed == asleepRoutes[route] {
			t.Errorf("%s for the admin token: %d %s", route, rec.Code, rec.Body)
		}
		if method != http.MethodGet && method != http.MethodDelete && asleepRoutes[route] {
			t.Errorf("%s changes something", route)
		}
	}
	for route := range asleepRoutes {
		if !slices.Contains(registeredRoutes(t), route) {
			t.Errorf("there is no route %s", route)
		}
	}
	me := decode[proto.Me](t, s.want(200, "a", "GET", "/v1/me", ""))
	if me.Owner.Suspended == nil || me.Owner.Suspended.Reason != "Contact support." {
		t.Errorf("%+v", me.Owner)
	}
	// A public preview, without a key, and without the reason.
	if rec := s.preview(id, 3000, "", "", false); rec.Code != 403 || strings.Contains(rec.Body.String(), "support") {
		t.Errorf("a preview: %d %s", rec.Code, rec.Body)
	}
	if rec := s.preview(other, 3000, "", "", false); rec.Code == 403 {
		t.Errorf("the preview of another owner: %d %s", rec.Code, rec.Body)
	}
	s.want(200, "b", "GET", "/v1/sandboxes/"+other, "")

	if rec := s.adm("DELETE", "/v1/sandboxes/"+id, "", proto.HeaderOwner+": a"); rec.Code != 204 {
		t.Errorf("the admin can't delete: %d %s", rec.Code, rec.Body)
	}
	s.applied("a")
}

// The node is told of every sandbox, and again when it is over; the times of the
// sandboxes stand still meanwhile.
func TestSuspensionReachesTheNode(t *testing.T) {
	st := store.NewMemory()
	s, n := ownerServer(t, st, false, nil)
	one, two := s.make("a", `{"timeout_sec":3600}`), s.make("a", `{}`)
	s.make("b", `{}`)
	end := *s.sandbox("a", one).ExpiresAt
	s.suspend("a")
	s.applied("a")
	want := []string{"PUT suspension " + one, "PUT suspension " + two}
	slices.Sort(want)
	if got := n.told(); !slices.Equal(got, want) {
		t.Fatalf("the node was told %v, want %v", got, want)
	}
	sb := admIn[proto.Sandbox](s, 200, "GET", "/v1/sandboxes/"+one, "", proto.HeaderOwner+": a")
	if sb.State != proto.StatePaused || sb.PauseReason != proto.PausedBySuspension {
		t.Errorf("%+v", sb)
	}

	// Its time doesn't run out, and the idle ones are not deleted.
	s.reapExpired(end.Add(time.Hour))
	if _, err := st.GetSandbox(t.Context(), one); err != nil {
		t.Fatalf("deleted while its owner is suspended: %v", err)
	}
	time.Sleep(30 * time.Millisecond) // rounds of the loop that find nothing to do
	if got := n.told(); len(got) != 2 {
		t.Errorf("told again: %v", got)
	}
	o := admIn[proto.Owner](s, 200, "DELETE", "/admin/v1/owners/a/suspension", "")
	if o.Suspension != nil {
		t.Fatalf("%+v", o.Suspension)
	}
	until(t, "the node told that it is over", func() bool { return len(n.told()) == 4 })
	if now := s.sandbox("a", one); !now.ExpiresAt.After(end) || now.ExpiresAt.After(end.Add(time.Minute)) {
		t.Errorf("ends at %s, it was %s", now.ExpiresAt, end)
	}
	admIn[proto.Owner](s, 200, "DELETE", "/admin/v1/owners/a/suspension", "") // again
}

// A call right after the end doesn't meet a node that wasn't told yet.
func TestCallRightAfterASuspension(t *testing.T) {
	s, n := ownerServer(t, store.NewMemory(), false, func(c *Config) { c.OwnerCheck = time.Hour })
	id := s.make("a", `{}`)
	s.suspend("a")
	s.applied("a")
	if _, err := s.cfg.Store.ResumeOwner(t.Context(), "a", time.Now()); err != nil { // as `sp owner resume` does
		t.Fatal(err)
	}
	s.want(200, "a", "GET", "/v1/sandboxes/"+id, "")
	if got := n.told(); !slices.Contains(got, "DELETE suspension "+id) {
		t.Errorf("the node was told %v", got)
	}
}

// An older node only knows a client's pause: what it paused for the suspension is
// resumed after it, what a client had paused is not.
func TestSuspensionOnAnOldNode(t *testing.T) {
	s, n := ownerServer(t, store.NewMemory(), true, nil)
	ran, paused := s.make("a", `{}`), s.make("a", `{}`)
	s.want(200, "a", "POST", "/v1/sandboxes/"+paused+"/pause", "")
	n.asked = nil
	s.suspend("a")
	s.applied("a")
	if got := n.told(); !slices.Equal(got, []string{"POST pause " + ran}) {
		t.Fatalf("the node was told %v", got)
	}
	admIn[proto.Owner](s, 200, "DELETE", "/admin/v1/owners/a/suspension", "")
	until(t, "all settled", func() bool {
		l, err := s.cfg.Store.ListUnsettled(context.Background())
		return err == nil && len(l) == 0
	})
	if got := n.told(); !slices.Equal(got, []string{"POST pause " + ran, "POST resume " + ran}) {
		t.Fatalf("the node was told %v", got)
	}
}

// A node that is away is pending, and told when it is back, also by a gateway
// that started since.
func TestSuspensionWaitsForTheNode(t *testing.T) {
	st := store.NewMemory()
	s, _ := ownerServer(t, st, false, nil)
	id := s.make("a", `{}`)
	nc, _ := s.nodes.get("n1")
	s.nodes.removeIfSame("n1", nc)
	s.suspend("a")
	time.Sleep(50 * time.Millisecond)
	if sus := s.suspensionOf("a"); sus.State != proto.SuspensionApplying || !slices.Equal(sus.Pending, []string{id}) {
		t.Fatalf("%+v", sus)
	}
	s.Close()
	keys := s.keys
	s, n := ownerServer(t, st, false, nil)
	s.keys["a"] = keys["a"]
	s.applied("a")
	if got := n.told(); !slices.Equal(got, []string{"PUT suspension " + id}) {
		t.Errorf("the node was told %v", got)
	}
	s.refused(403, proto.CodeOwnerSuspended, "a", "GET", "/v1/sandboxes", "")
}

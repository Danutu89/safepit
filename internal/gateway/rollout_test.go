package gateway

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

const secretPath = "/admin/v1/owners/a/secrets/"

func rolloutServer(t *testing.T, st store.Store) (*testServer, *policyNode) {
	s, node := policyServer(t, st, func(c *Config) { c.PolicyKey, c.OwnerCheck = testClusterSecret, 20*time.Millisecond })
	s.addAdmin()
	return s, node
}

func (s *testServer) secretIs(name, value string) proto.AdminSecret {
	s.t.Helper()
	return admIn[proto.AdminSecret](s, 200, "PUT", secretPath+name+"/value", fmt.Sprintf(`{"value":%q}`, value))
}

func (s *testServer) rolled(name string, want ...string) {
	s.t.Helper()
	var got *proto.Rollout
	until(s.t, "rollout of "+name+" done", func() bool {
		got = admIn[proto.AdminSecret](s, 200, "GET", secretPath+name, "").Rollout
		return len(got.Pending) == 0
	})
	if got.Sandboxes != len(want) || got.Applied != len(want) || len(got.Failed) != 0 {
		s.t.Fatalf("rollout %+v, want all of %v", got, want)
	}
}

func (n *policyNode) pushed() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.pushes
}

const usesGh = `{"egress":{"allow_domains":["x.org"],"credentials":[{"secret":"gh"}]}}`

func TestNewValuesReachSandboxes(t *testing.T) {
	s, node := rolloutServer(t, store.NewMemory())
	put := func(name, body string) proto.AdminSecret {
		t.Helper()
		return admIn[proto.AdminSecret](s, 201, "PUT", secretPath+name, body)
	}
	if ro := put("gh", `{"bindings":[{"domain":"x.org","header":"Authorization","format":"bearer"}],"value":"v-1"}`).Rollout; ro == nil || ro.Version != 1 || ro.Sandboxes != 0 || ro.Pending == nil || ro.Failed == nil {
		t.Fatalf("%+v", ro)
	}
	put("npm", `{"bindings":[{"domain":"n.org","header":"Authorization"}],"value":"n-1"}`)
	s.addKey("k", &proto.KeyPolicy{Secrets: []string{"gh"}, Egress: allow("x.org")}, "")

	awake, asleep, byKey, other := s.make("a", usesGh), s.make("a", usesGh), s.make("k", `{}`), s.make("a", `{"egress":{"credentials":[{"secret":"npm"}]}}`)
	// A value of the request is nobody's, even the same one.
	own := s.make("a", `{"egress":{"credentials":[{"domain":"x.org","header":"Authorization","value":"Bearer v-1"}]}}`)
	sb, _ := s.cfg.Store.GetSandbox(t.Context(), asleep)
	sb.State = proto.StateHibernated
	if err := s.cfg.Store.UpdateSandbox(t.Context(), sb); err != nil {
		t.Fatal(err)
	}
	const before, after = "x.org Authorization Bearer v-1", "x.org Authorization Bearer v-2"
	if got := node.creds(awake); got != before { // without the name of the secret
		t.Fatalf("made with %q", got)
	}

	if sec := s.secretIs("gh", "v-2"); sec.Rollout == nil || sec.Rollout.Version != 2 || sec.Rollout.Sandboxes != 3 {
		t.Fatalf("%+v", sec.Rollout)
	}
	s.rolled("gh", awake, asleep, byKey)
	for _, id := range []string{awake, asleep, byKey} {
		if got := node.creds(id); got != after {
			t.Errorf("%s has %q", id, got)
		}
	}
	if node.creds(other) != "n.org Authorization n-1" || node.creds(own) != before || node.pushed() != 3 {
		t.Errorf("others were touched: %q %q, %d pushes", node.creds(other), node.creds(own), node.pushed())
	}
	if sb, _ = s.cfg.Store.GetSandbox(t.Context(), asleep); sb.State != proto.StateHibernated {
		t.Error("it was woken")
	}
	if l := admIn[[]proto.AdminSecret](s, 200, "GET", "/admin/v1/owners/a/secrets", ""); len(l) != 2 || l[0].Rollout != nil {
		t.Errorf("listed as %+v", l)
	}

	// New places go the same way, and allow_http stays.
	s.want(http.StatusOK, "a", "PATCH", "/v1/sandboxes/"+awake+"/egress", `{"credentials":[{"secret":"gh","allow_http":true}]}`)
	admIn[proto.AdminSecret](s, 200, "PUT", secretPath+"gh", `{"bindings":[{"domain":"x.org","header":"X-Key"},{"domain":"y.org","header":"X-Key"}],"env":["GH"],"value":"v-3"}`)
	s.rolled("gh", awake, asleep, byKey)
	p := node.policy(awake)
	if node.creds(awake) != "x.org X-Key v-3, y.org X-Key v-3" || !p.Credentials[1].AllowHTTP || p.Credentials[0].Env["GH"] != DefaultPlaceholder || len(p.AllowDomains) != 1 {
		t.Errorf("%+v", p)
	}
	if node.policy(asleep).Credentials[0].AllowHTTP {
		t.Error("allow_http from another sandbox")
	}
	// A key with a policy can go on with what its sandbox has now.
	s.want(http.StatusOK, "k", "PATCH", "/v1/sandboxes/"+byKey+"/egress", `{"credentials":[{"secret":"gh"}]}`)
	if got := node.creds(s.fork("a", awake).ID); got != "x.org X-Key v-3, y.org X-Key v-3" {
		t.Errorf("a copy has %q", got)
	}

	// Without the secret in its rules, a sandbox gets no more of it.
	s.want(http.StatusOK, "a", "PATCH", "/v1/sandboxes/"+asleep+"/egress", `{"credentials":[]}`)
	s.secretIs("gh", "v-4")
	until(t, "v-4 is out", func() bool { return strings.Contains(node.creds(byKey), "v-4") })
	if got := node.creds(asleep); got != "" {
		t.Errorf("it got %q back", got)
	}
}

// The secrets of two owners can have the same name.
func TestRolloutStaysWithItsOwner(t *testing.T) {
	s, node := rolloutServer(t, store.NewMemory())
	for _, owner := range []string{"a", "b"} {
		admIn[proto.AdminSecret](s, 201, "PUT", "/admin/v1/owners/"+owner+"/secrets/gh", `{"bindings":[{"domain":"x.org","header":"H"}],"value":"of-`+owner+`"}`)
	}
	theirs, mine := s.make("b", usesGh), s.make("a", usesGh)
	s.secretIs("gh", "new")
	s.rolled("gh", mine)
	if node.creds(mine) != "x.org H new" || node.creds(theirs) != "x.org H of-b" {
		t.Errorf("mine %q, theirs %q", node.creds(mine), node.creds(theirs))
	}
	if ro := admIn[proto.AdminSecret](s, 200, "GET", "/admin/v1/owners/b/secrets/gh", "").Rollout; ro.Sandboxes != 1 || ro.Applied != 1 {
		t.Errorf("%+v", ro)
	}
}

func TestDeletedSecretIsRefusedInSandboxes(t *testing.T) {
	s, node := rolloutServer(t, store.NewMemory())
	body := `{"bindings":[{"domain":"x.org","header":"Authorization"}],"env":["GH"],"value":"v-1"}`
	admIn[proto.AdminSecret](s, 201, "PUT", secretPath+"gh", body)
	s.addKey("k", &proto.KeyPolicy{Secrets: []string{"gh"}, Egress: allow("x.org")}, "")
	id, byKey := s.make("a", usesGh), s.make("k", `{}`)
	s.addKey("k2", nil, "")
	if err := s.cfg.Store.RevokeAPIKey(t.Context(), "keyk", time.Now()); err != nil { // only sandboxes use it now
		t.Fatal(err)
	}
	s.admCode(409, proto.CodeSecretInUse, "DELETE", secretPath+"gh", "")
	admIn[struct{}](s, 204, "DELETE", secretPath+"gh?force=true", "")
	until(t, "both lost it", func() bool { return !strings.Contains(node.creds(id)+node.creds(byKey), "v-1") })
	for _, id := range []string{id, byKey} {
		if c := node.policy(id).Credentials; len(c) != 1 || !c[0].Gone || c[0].Domain != "x.org" {
			t.Errorf("%+v", c)
		}
	}
	// The place it was for stays closed when something else changes, and in a copy.
	s.want(http.StatusOK, "a", "PATCH", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["x.org","y.org"]}`)
	if c := node.policy(id).Credentials; len(c) != 1 || !c[0].Gone {
		t.Errorf("after a change: %+v", c)
	}
	if c := node.policy(s.fork("a", id).ID).Credentials; len(c) != 1 || !c[0].Gone {
		t.Errorf("in a copy: %+v", c)
	}
	s.want(http.StatusBadRequest, "a", "POST", "/v1/sandboxes", `{"egress":{"credentials":[{"domain":"x.org","header":"H","value":"v","gone":true}]}}`)

	admIn[proto.AdminSecret](s, 201, "PUT", secretPath+"gh", strings.Replace(body, "v-1", "v-9", 1))
	until(t, "both have it again", func() bool {
		return node.creds(id) == "x.org Authorization v-9" && node.creds(byKey) == "x.org Authorization v-9"
	})
	if node.policy(id).Credentials[0].Gone {
		t.Error("still gone")
	}
}

// A node that can't be reached, or fails, gets the value when it can.
func TestRolloutIsTriedAgain(t *testing.T) {
	s, node := rolloutServer(t, store.NewMemory())
	admIn[proto.AdminSecret](s, 201, "PUT", secretPath+"gh", `{"bindings":[{"domain":"x.org","header":"H"}],"value":"v-1"}`)
	id := s.make("a", usesGh)
	node.mu.Lock()
	node.onPush = func(n int, w http.ResponseWriter) bool {
		if n < 4 {
			http.Error(w, "not now", http.StatusInternalServerError)
			return true
		}
		return false
	}
	node.mu.Unlock()
	if ro := s.secretIs("gh", "v-2").Rollout; len(ro.Pending) != 1 || ro.Pending[0] != id || ro.Applied != 0 {
		t.Errorf("%+v", ro)
	}
	s.rolled("gh", id)
	if node.creds(id) != "x.org H v-2" || node.pushed() != 4 {
		t.Errorf("%q after %d pushes", node.creds(id), node.pushed())
	}
}

// What the sandbox can't have is said, and the rest goes on.
func TestRolloutThatCanNotBe(t *testing.T) {
	s, node := rolloutServer(t, store.NewMemory())
	bind := func(host, value string) string {
		return `{"bindings":[{"domain":"` + host + `","header":"H"}],"value":"` + value + `"}`
	}
	admIn[proto.AdminSecret](s, 201, "PUT", secretPath+"gh", bind("x.org", "v-1"))
	admIn[proto.AdminSecret](s, 201, "PUT", secretPath+"npm", bind("n.org", "n-1"))
	id := s.make("a", `{"egress":{"credentials":[{"secret":"gh"},{"secret":"npm"}]}}`)
	admIn[proto.AdminSecret](s, 200, "PUT", secretPath+"gh", bind("n.org", "v-2"))
	s.secretIs("npm", "n-2")
	s.rolled("npm", id)
	ro := admIn[proto.AdminSecret](s, 200, "GET", secretPath+"gh", "").Rollout
	if ro.Applied != 0 || len(ro.Failed) != 1 || ro.Failed[0].SandboxID != id || !strings.Contains(ro.Failed[0].Error, "n.org") || strings.Contains(ro.Failed[0].Error, "v-") {
		t.Errorf("%+v", ro)
	}
	if got := node.creds(id); got != "x.org H v-1, n.org H n-2" {
		t.Errorf("it has %q", got)
	}
	admIn[proto.AdminSecret](s, 200, "PUT", secretPath+"gh", bind("x.org", "v-3"))
	s.rolled("gh", id)
	if got := node.creds(id); got != "x.org H v-3, n.org H n-2" {
		t.Errorf("then it has %q", got)
	}
}

// A request that may wake a sandbox waits until it has the new value.
func TestWakeWithNewValue(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), func(c *Config) { c.PolicyKey, c.OwnerCheck = testClusterSecret, time.Hour })
	s.putSecret("gh", "x.org", "v-1")
	id := s.make("a", usesGh)
	s.putSecret("gh", "x.org", "v-2") // by another program: nobody tells this server
	if node.creds(id) != "x.org Authorization v-1" {
		t.Fatal("it has the new value already")
	}
	s.sandbox("a", id) // looking at it is not using it
	s.call(t.Context(), "a", "POST", "/v1/sandboxes/"+id+"/exec", `{"cmd":["true"]}`)
	if got := node.creds(id); got != "x.org Authorization v-2" {
		t.Errorf("it ran with %q", got)
	}
}

// The gateway stops between the change of the rules and the answer of the node.
func TestRolloutAfterRestart(t *testing.T) {
	st := store.NewMemory()
	s, node := secretServer(t, st)
	s.putSecret("gh", "x.org", "v-1")
	id := s.make("a", usesGh)
	sb, _ := st.GetSandbox(t.Context(), id)
	p := s.openPolicy(sb)
	p.AllowDomains = []string{"new.org"}
	sealed, err := s.sealPolicy(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSandboxEgress(t.Context(), id, sealed, notKnown(p)...); err != nil {
		t.Fatal(err)
	}
	s.putSecret("gh", "x.org", "v-2")
	s.Close()

	again, _ := policyServer(t, st, func(c *Config) { c.PolicyKey, c.OwnerCheck = testClusterSecret, 20*time.Millisecond })
	nc, _ := s.nodes.get("n1")
	again.nodes.put(newNodeConn("n1", "tok", nc.base))
	until(t, "the node has what is on record", func() bool {
		return node.creds(id) == "x.org Authorization v-2" && node.policy(id).AllowDomains[0] == "new.org"
	})
}

// Sandboxes from before the upgrade have values without names.
func TestSandboxesFromBeforeFollowTheirSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "safepit.db")
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, node := secretServer(t, st)
	s.putConfig("gh", "v-1", SecretConfig{Bindings: []Binding{to("x.org", "A", ""), to("y.org", "A", "")}})
	s.putConfig("npm", "n-1", SecretConfig{Bindings: []Binding{to("n.org", "A", "")}})
	old := func(creds ...proto.Credential) string {
		t.Helper()
		id := s.make("a", `{"egress":{}}`)
		sealed, err := s.sealPolicy(&proto.EgressPolicy{Credentials: creds})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetSandboxEgress(t.Context(), id, sealed); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE sandboxes SET secret_state = 0 WHERE id = ?", id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	x, y := proto.Credential{Domain: "x.org", Header: "A", Value: "v-1"}, proto.Credential{Domain: "y.org", Header: "A", Value: "v-1", AllowHTTP: true}
	both, half := old(x, y), old(x)
	stale := old(proto.Credential{Domain: "n.org", Header: "A", Value: "n-0"})
	changed := old(x, y)
	s.want(http.StatusOK, "a", "PATCH", "/v1/sandboxes/"+changed+"/egress", `{"allow_domains":["z.org"]}`)

	s.addAdmin()
	s.secretIs("gh", "v-2") // matched before the value goes away
	s.secretIs("npm", "n-2")
	s.kickOwners()
	until(t, "they have the new value", func() bool {
		return strings.Contains(node.creds(both), "v-2") && strings.Contains(node.creds(changed), "v-2")
	})
	s.rolled("gh", both, changed)
	if p := node.policy(both); node.creds(both) != "x.org A v-2, y.org A v-2" || !p.Credentials[1].AllowHTTP {
		t.Errorf("%+v", p)
	}
	for id, want := range map[string]string{half: "v-1", stale: "n-0"} {
		sb, _ := st.GetSandbox(t.Context(), id)
		if p := s.openPolicy(sb); p.Credentials[0].Value != want || sb.SecretState != store.SecretsSettled {
			t.Errorf("%+v, state %d", p, sb.SecretState)
		}
	}
	// It is said again from which secret the value is, and follows that one.
	s.want(http.StatusOK, "a", "PATCH", "/v1/sandboxes/"+stale+"/egress", `{"credentials":[{"secret":"npm"}]}`)
	s.secretIs("npm", "n-3")
	s.rolled("npm", stale)
}

// Changes of rules, new values and requests all at once: at the end the node
// has the last value and the last rules.
func TestRolloutConcurrent(t *testing.T) {
	s, node := rolloutServer(t, store.NewMemory())
	admIn[proto.AdminSecret](s, 201, "PUT", secretPath+"gh", `{"bindings":[{"domain":"x.org","header":"H"}],"value":"v-0"}`)
	ids := []string{s.make("a", usesGh), s.make("a", usesGh), s.make("a", usesGh)}
	var wg sync.WaitGroup
	for i := 1; i <= 10; i++ {
		s.secretIs("gh", fmt.Sprintf("v-%d", i))
		for _, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.call(t.Context(), "a", "PATCH", "/v1/sandboxes/"+id+"/egress", fmt.Sprintf(`{"allow_domains":["d%d.org"]}`, i))
			}()
		}
	}
	wg.Wait()
	s.rolled("gh", ids...)
	for _, id := range ids {
		sb, err := s.cfg.Store.GetSandbox(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if p := s.openPolicy(sb); node.creds(id) != "x.org H v-10" || node.policy(id).AllowDomains[0] != p.AllowDomains[0] {
			t.Errorf("the node has %+v, on record is %+v", node.policy(id), p)
		}
	}
}

// Stores that fail don't let a policy out that isn't on record.
type noSecrets struct{ *store.Memory }

func (noSecrets) ListSecrets(context.Context, string) ([]store.Secret, error) {
	return nil, errors.New("disk on fire")
}

func TestRefreshedNeedsTheStore(t *testing.T) {
	s, _ := secretServer(t, noSecrets{store.NewMemory()})
	p := &proto.EgressPolicy{Credentials: []proto.Credential{{Domain: "x.org", Header: "H", Value: "v", Secret: "gh"}}}
	if _, _, err := s.refreshed(t.Context(), "a", nil, p); err == nil {
		t.Error("no error")
	}
}

// A copy that a restricted key made of a sandbox with another secret for the
// same place follows the secret of the key, never the other one.
func TestCopyFollowsTheSecretOfItsKey(t *testing.T) {
	for _, value := range []string{"d-1", "g-1"} { // the values may even be the same
		s, node := rolloutServer(t, store.NewMemory())
		s.putSecret("gh", "x.org", "g-1")
		s.putSecret("deploy", "x.org", value)
		s.addKey("k", &proto.KeyPolicy{Egress: allow("x.org"), Secrets: []string{"gh"}}, "")
		id := s.make("k", `{}`)
		s.want(204, "a", "PUT", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["x.org"],"credentials":[{"secret":"deploy"}]}`)
		fork := s.fork("k", id).ID
		if got := node.creds(fork); got != "x.org Authorization g-1" {
			t.Errorf("the copy has %q", got)
		}
		s.secretIs("deploy", "d-2")
		s.rolled("deploy", id)
		s.secretIs("gh", "g-2")
		s.rolled("gh", fork)
		if got := node.creds(fork); got != "x.org Authorization g-2" {
			t.Errorf("after both are new, the copy has %q", got)
		}
	}
}

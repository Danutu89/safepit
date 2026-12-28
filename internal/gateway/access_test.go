package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *testServer) access(code int, key, method, path, body string) proto.AccessRequest {
	s.t.Helper()
	var ar proto.AccessRequest
	if err := json.Unmarshal([]byte(s.want(code, key, method, path, body)), &ar); err != nil {
		s.t.Fatal(err)
	}
	return ar
}

func (s *testServer) accessList(key, query string) []proto.AccessRequest {
	s.t.Helper()
	var l []proto.AccessRequest
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, key, "GET", "/v1/access-requests"+query, "")), &l); err != nil {
		s.t.Fatal(err)
	}
	if l == nil {
		s.t.Fatal("a null list")
	}
	return l
}

func TestAccessRequestApproved(t *testing.T) {
	st := store.NewMemory()
	s, node := policyServer(t, st, nil)
	id := s.make("a", `{"egress":{"allow_domains":["x.org"],"credentials":[{"domain":"x.org","header":"X-Key","value":"v1"}]}}`)
	path := "/v1/sandboxes/" + id + "/access-requests"

	ar := s.access(http.StatusCreated, "a", "POST", path, `{"hosts":["PyPI.org:443","files.pythonhosted.org","pypi.org","x.org"],"reason":"pip install"}`)
	if ar.State != proto.AccessPending || ar.SandboxID != id || fmt.Sprint(ar.Hosts) != "[files.pythonhosted.org pypi.org]" || ar.Reason != "pip install" || ar.DecidedAt != nil {
		t.Fatalf("made %+v: x.org is allowed already, the rest canonical", ar)
	}
	// Asking again while it is pending gives the same one.
	if again := s.access(http.StatusOK, "a", "POST", path, `{"hosts":["pypi.org","files.pythonhosted.org"]}`); again.ID != ar.ID {
		t.Fatalf("again: %+v", again)
	}
	if l := s.accessList("a", "?state=pending"); len(l) != 1 || l[0].ID != ar.ID {
		t.Fatalf("pending: %+v", l)
	}
	if p := node.policy(id); !slices.Equal(p.AllowDomains, []string{"x.org"}) {
		t.Fatalf("a request changed the policy: %v", p.AllowDomains)
	}

	got := s.access(http.StatusOK, "a", "POST", "/v1/access-requests/"+ar.ID+"/approve", "")
	if got.State != proto.AccessApproved || got.DecidedAt == nil {
		t.Fatalf("approved: %+v", got)
	}
	p := node.policy(id)
	if !slices.Equal(p.AllowDomains, []string{"x.org", "files.pythonhosted.org", "pypi.org"}) || len(p.Credentials) != 1 || p.Credentials[0].Value != "v1" {
		t.Fatalf("node has %+v: the hosts added, the credential kept", p)
	}
	sb, _ := st.GetSandbox(t.Context(), id)
	if rec := s.openPolicy(sb); !slices.Equal(rec.AllowDomains, p.AllowDomains) {
		t.Fatalf("record %v, node %v", rec.AllowDomains, p.AllowDomains)
	}
	s.want(http.StatusConflict, "a", "POST", "/v1/access-requests/"+ar.ID+"/approve", "")
	s.want(http.StatusConflict, "a", "POST", "/v1/access-requests/"+ar.ID+"/deny", "")
	if body := s.want(http.StatusConflict, "a", "POST", path, `{"hosts":["pypi.org"]}`); !strings.Contains(body, "already allowed") {
		t.Fatalf("asking for what is allowed: %s", body)
	}
	if l := s.accessList("a", ""); len(l) != 1 || l[0].State != proto.AccessApproved {
		t.Fatalf("all: %+v", l)
	}

	// Denied, nothing changes.
	ar = s.access(http.StatusCreated, "a", "POST", path, `{"hosts":["evil.example"]}`)
	if got := s.access(http.StatusOK, "a", "POST", "/v1/access-requests/"+ar.ID+"/deny", ""); got.State != proto.AccessDenied {
		t.Fatalf("denied: %+v", got)
	}
	if q := node.policy(id); !slices.Equal(q.AllowDomains, p.AllowDomains) {
		t.Fatalf("a denial changed the policy: %v", q.AllowDomains)
	}
	s.want(http.StatusBadRequest, "a", "GET", "/v1/access-requests?state=maybe", "")
	if l := s.accessList("a", "?state=denied&sandbox="+id); len(l) != 1 || l[0].ID != ar.ID {
		t.Fatalf("denied: %+v", l)
	}

	// They go with the sandbox.
	s.want(http.StatusNoContent, "a", "DELETE", "/v1/sandboxes/"+id, "")
	if l := s.accessList("a", ""); len(l) != 0 {
		t.Fatalf("after the sandbox: %+v", l)
	}
	s.want(http.StatusNotFound, "a", "POST", "/v1/access-requests/"+ar.ID+"/deny", "")
}

// Another owner sees nothing of them, and can't decide them.
func TestAccessRequestsOfAnotherOwner(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	id := s.make("a", `{}`)
	ar := s.access(http.StatusCreated, "a", "POST", "/v1/sandboxes/"+id+"/access-requests", `{"hosts":["pypi.org"]}`)
	s.want(http.StatusNotFound, "b", "POST", "/v1/sandboxes/"+id+"/access-requests", `{"hosts":["pypi.org"]}`)
	for _, q := range []string{"", "?sandbox=" + id, "?state=pending"} {
		if l := s.accessList("b", q); len(l) != 0 {
			t.Fatalf("b sees %+v", l)
		}
	}
	s.want(http.StatusNotFound, "b", "POST", "/v1/access-requests/"+ar.ID+"/approve", "")
	s.want(http.StatusNotFound, "b", "POST", "/v1/access-requests/"+ar.ID+"/deny", "")
	s.want(http.StatusNotFound, "a", "POST", "/v1/access-requests/nope/approve", "")
	if p := node.policy(id); p != nil && len(p.AllowDomains) != 0 {
		t.Fatalf("policy %v", p.AllowDomains)
	}
	if l := s.accessList("a", ""); len(l) != 1 || l[0].State != proto.AccessPending {
		t.Fatalf("a: %+v", l)
	}
}

// A token bound to a sandbox never decides, even its own sandbox's.
func TestAccessRequestNotDecidedByABoundToken(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	id := s.make("a", `{}`)
	ar := s.access(http.StatusCreated, "a", "POST", "/v1/sandboxes/"+id+"/access-requests", `{"hosts":["pypi.org"]}`)
	s.addKey("bound", nil, id)
	s.want(http.StatusForbidden, "bound", "POST", "/v1/access-requests/"+ar.ID+"/approve", "")
	s.want(http.StatusForbidden, "bound", "POST", "/v1/access-requests/"+ar.ID+"/deny", "")
	// Below the route as well.
	c := caller{owner: "a", keyID: s.keyID("a"), sandboxID: id, tokenID: "keybound"}
	if _, err := s.decideAccess(t.Context(), c, ar.ID, true); err == nil || !strings.Contains(err.Error(), "bound") {
		t.Fatalf("bound token: %v", err)
	}
	if p := node.policy(id); p != nil && len(p.AllowDomains) != 0 {
		t.Fatalf("policy %v", p.AllowDomains)
	}
}

// A key with limits approves no more than PATCH egress would let it: it can
// only narrow the policy of its sandboxes, and sees only theirs.
func TestAccessRequestAndALimitedKey(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	s.addKey("lim", &proto.KeyPolicy{Egress: allow("x.org", "pypi.org")}, "")
	mine := s.make("lim", `{"egress":{"allow_domains":["x.org"]}}`)
	other := s.make("a", `{}`)
	ar := s.access(http.StatusCreated, "lim", "POST", "/v1/sandboxes/"+mine+"/access-requests", `{"hosts":["pypi.org"]}`)
	s.want(http.StatusForbidden, "lim", "PATCH", "/v1/sandboxes/"+mine+"/egress", `{"allow_domains":["x.org","pypi.org"]}`)
	s.want(http.StatusForbidden, "lim", "POST", "/v1/access-requests/"+ar.ID+"/approve", "")
	if l := s.accessList("lim", "?state=pending"); len(l) != 1 || l[0].ID != ar.ID {
		t.Fatalf("still pending: %+v", l)
	}
	theirs := s.access(http.StatusCreated, "a", "POST", "/v1/sandboxes/"+other+"/access-requests", `{"hosts":["pypi.org"]}`)
	if l := s.accessList("lim", ""); len(l) != 1 || l[0].ID != ar.ID {
		t.Fatalf("lim sees %+v", l)
	}
	s.want(http.StatusNotFound, "lim", "POST", "/v1/access-requests/"+theirs.ID+"/deny", "")
	s.want(http.StatusNotFound, "lim", "POST", "/v1/sandboxes/"+other+"/access-requests", `{"hosts":["pypi.org"]}`)
	if l := s.accessList("a", ""); len(l) != 2 {
		t.Fatalf("a sees %+v", l)
	}
	// The key without limits does.
	s.access(http.StatusOK, "a", "POST", "/v1/access-requests/"+ar.ID+"/approve", "")
	if p := node.policy(mine); !slices.Equal(p.AllowDomains, []string{"x.org", "pypi.org"}) {
		t.Fatalf("policy %v", p.AllowDomains)
	}
}

func TestAccessRequestRefused(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	id := s.make("a", `{}`)
	path := "/v1/sandboxes/" + id + "/access-requests"
	many := make([]string, maxAccessHosts+1)
	for i := range many {
		many[i] = fmt.Sprintf(`"h%d.org"`, i)
	}
	for _, body := range []string{
		`{"hosts":["*"]}`, `{"hosts":["*.com"]}`, `{"hosts":["10.0.0.1"]}`, `{"hosts":["192.168.1.10:80"]}`, `{"hosts":["169.254.169.254"]}`,
		`{"hosts":["fd00:ec2::254"]}`, `{"hosts":["localhost"]}`, `{"hosts":["metadata.google.internal"]}`, `{"hosts":["https://pypi.org/simple"]}`,
		`{"hosts":["pypi.org","127.0.0.1"]}`, `{"hosts":[]}`, `{}`, `{"hosts":["a\u001bb.org"]}`,
		`{"hosts":[` + strings.Join(many, ",") + `]}`,
		`{"hosts":["pypi.org"],"reason":"` + strings.Repeat("x", maxAccessReason+1) + `"}`,
		`{"hosts":["pypi.org"],"reason":"a\u0000b"}`,
		`{"hosts":"pypi.org"}`,
	} {
		s.want(http.StatusBadRequest, "a", "POST", path, body)
	}
	if l := s.accessList("a", ""); len(l) != 0 {
		t.Fatalf("made %+v", l)
	}
	for i := range maxPendingAccess {
		s.access(http.StatusCreated, "a", "POST", path, fmt.Sprintf(`{"hosts":["h%d.org"]}`, i))
	}
	if body := s.want(http.StatusConflict, "a", "POST", path, `{"hosts":["more.org"]}`); !strings.Contains(body, "waiting for a human") {
		t.Fatalf("over the limit: %s", body)
	}
	// One that is pending is still given back.
	s.access(http.StatusOK, "a", "POST", path, `{"hosts":["h0.org"]}`)
}

// Two approvals at once, on two replicas: one approves, the other finds it
// approved, and the hosts are added once.
func TestAccessRequestApprovedTwiceAtOnce(t *testing.T) {
	st := store.NewMemory()
	s1, node := policyServer(t, st, func(c *Config) { c.PolicyKey = "k" })
	s2 := newTestServer(t, st, func(c *Config) { c.PolicyKey = "k" })
	nc, err := s1.resolveNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	s2.nodes.put(newNodeConn("n1", "tok", nc.base))
	s2.keys = s1.keys
	for round := range 5 {
		id := s1.make("a", `{"egress":{"allow_domains":["x.org"]}}`)
		ar := s1.access(http.StatusCreated, "a", "POST", "/v1/sandboxes/"+id+"/access-requests", `{"hosts":["pypi.org"]}`)
		codes := make(chan int, 2)
		for _, s := range []*testServer{s1, s2} {
			go func() {
				codes <- s.call(context.Background(), "a", "POST", "/v1/access-requests/"+ar.ID+"/approve", "").Code
			}()
		}
		got := []int{<-codes, <-codes}
		slices.Sort(got)
		if !slices.Equal(got, []int{http.StatusOK, http.StatusConflict}) {
			t.Fatalf("round %d: %v", round, got)
		}
		if p := node.policy(id); !slices.Equal(p.AllowDomains, []string{"x.org", "pypi.org"}) {
			t.Fatalf("round %d: %v", round, p.AllowDomains)
		}
	}
}

// An approval and another change of the policy at once: either order, the
// record and the node agree, and an approved request's hosts are there unless
// the other change came after it and replaced them.
func TestAccessRequestApprovedAgainstAPatch(t *testing.T) {
	st := store.NewMemory()
	s, node := policyServer(t, st, nil)
	orders := map[string]bool{}
	for round := range 12 {
		id := s.make("a", `{"egress":{"allow_domains":["x.org"]}}`)
		ar := s.access(http.StatusCreated, "a", "POST", "/v1/sandboxes/"+id+"/access-requests", `{"hosts":["pypi.org"]}`)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if rec := s.call(context.Background(), "a", "POST", "/v1/access-requests/"+ar.ID+"/approve", ""); rec.Code != http.StatusOK {
				t.Errorf("approve: %d %s", rec.Code, rec.Body)
			}
		}()
		go func() {
			defer wg.Done()
			if rec := s.call(context.Background(), "a", "PATCH", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["x.org","y.org"]}`); rec.Code != http.StatusOK {
				t.Errorf("patch: %d %s", rec.Code, rec.Body)
			}
		}()
		wg.Wait()
		sb, _ := st.GetSandbox(t.Context(), id)
		rec, live := s.openPolicy(sb).AllowDomains, node.policy(id).AllowDomains
		if !slices.Equal(rec, live) {
			t.Fatalf("round %d: record %v, node %v", round, rec, live)
		}
		switch {
		case slices.Equal(live, []string{"x.org", "y.org", "pypi.org"}):
			orders["patch first"] = true
		case slices.Equal(live, []string{"x.org", "y.org"}):
			orders["approval first"] = true
		default:
			t.Fatalf("round %d: %v", round, live)
		}
		if l := s.accessList("a", "?sandbox="+id); len(l) != 1 || l[0].State != proto.AccessApproved {
			t.Fatalf("round %d: %+v", round, l)
		}
	}
	t.Log(orders)
}

// An approval and a denial at once: one of them wins, and only an approval
// changes the policy.
func TestAccessRequestApprovedAndDeniedAtOnce(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	for round := range 8 {
		id := s.make("a", `{}`)
		ar := s.access(http.StatusCreated, "a", "POST", "/v1/sandboxes/"+id+"/access-requests", `{"hosts":["pypi.org"]}`)
		codes := make(chan string, 2)
		for _, op := range []string{"approve", "deny"} {
			go func() {
				codes <- fmt.Sprint(op, s.call(context.Background(), "a", "POST", "/v1/access-requests/"+ar.ID+"/"+op, "").Code)
			}()
		}
		got := []string{<-codes, <-codes}
		slices.Sort(got)
		l := s.accessList("a", "?sandbox="+id)
		allowed := node.policy(id) != nil && slices.Contains(node.policy(id).AllowDomains, "pypi.org")
		switch fmt.Sprint(got) {
		case "[approve200 deny409]":
			if l[0].State != proto.AccessApproved || !allowed {
				t.Fatalf("round %d: approved, but %s %v", round, l[0].State, allowed)
			}
		case "[approve409 deny200]":
			if l[0].State != proto.AccessDenied || allowed {
				t.Fatalf("round %d: denied, but %s %v", round, l[0].State, allowed)
			}
		default:
			t.Fatalf("round %d: %v", round, got)
		}
	}
}

func TestEgressBlockedComesFromTheNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	calls := make(chan string, 1)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.RequestURI()
		writeJSON(w, http.StatusOK, []proto.BlockedHost{{Host: "pypi.org", Port: 443, Count: 2}})
	}))
	s.addSandbox("sb1", "a")
	const path = "/v1/sandboxes/sb1/egress/blocked"
	if got := strings.TrimSpace(s.want(http.StatusOK, "a", "GET", path+"?within_ms=1500", "")); !strings.HasPrefix(got, `[{"host":"pypi.org","port":443,"count":2,`) {
		t.Errorf("blocked: %s", got)
	}
	if got := <-calls; got != "GET /internal/v1/sandboxes/sb1/egress/blocked?within_ms=1500" {
		t.Errorf("the node got %s", got)
	}
	s.want(http.StatusOK, "a", "GET", path, "")
	if got := <-calls; got != "GET /internal/v1/sandboxes/sb1/egress/blocked" {
		t.Errorf("the node got %s", got)
	}
	for _, q := range []string{"?within_ms=-1", "?within_ms=x", "?within_ms=1%26x=1"} {
		s.want(http.StatusBadRequest, "a", "GET", path+q, "")
	}
	s.want(http.StatusNotFound, "b", "GET", path, "")
	if len(calls) > 0 {
		t.Errorf("the node got %s", <-calls)
	}
}

func TestEgressBlockedOnAnOldNode(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	if body := s.want(http.StatusConflict, "a", "GET", "/v1/sandboxes/sb1/egress/blocked", ""); !strings.Contains(body, "upgrade") {
		t.Errorf("answer: %s", body)
	}
}

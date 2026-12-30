package gateway

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// askedFor is a sandbox that may reach x.org, and a pending request for pypi.org.
func askedFor(t *testing.T) (s *testServer, st *badStore, node *policyNode, id, decide string) {
	t.Helper()
	st = newBadStore()
	s, node = policyServer(t, st, nil)
	id = s.make("a", `{"egress":{"allow_domains":["x.org"]}}`)
	ar := s.access(201, "a", "POST", "/v1/sandboxes/"+id+"/access-requests", `{"hosts":["pypi.org"]}`)
	return s, st, node, id, "/v1/access-requests/" + ar.ID
}

// allowed checks that the node and the record both allow just hosts.
func allowed(t *testing.T, s *testServer, st *badStore, node *policyNode, id string, hosts ...string) {
	t.Helper()
	if got := node.policy(id).AllowDomains; !slices.Equal(got, hosts) {
		t.Errorf("the node allows %v, want %v", got, hosts)
	}
	sb, err := st.Memory.GetSandbox(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.openPolicy(sb).AllowDomains; !slices.Equal(got, hosts) {
		t.Errorf("the record allows %v, want %v", got, hosts)
	}
}

// An approval that fails before the policy is on record opens nothing, and the
// request stays there to be approved.
func TestApprovalThatFailsOpensNothing(t *testing.T) {
	for _, method := range []string{"GetAccessRequest", "AcquireLease", "SetSandboxEgress"} {
		s, st, node, id, decide := askedFor(t)
		st.breaks(method, 1)
		s.wantFailure(503, "a", "POST", decide+"/approve", "")
		allowed(t, s, st, node, id, "x.org")
		st.mend()
		if l := s.accessList("a", "?state=pending"); len(l) != 1 {
			t.Errorf("%s: pending after the failure: %+v", method, l)
		}
		s.access(200, "a", "POST", decide+"/approve", "")
		allowed(t, s, st, node, id, "x.org", "pypi.org")
	}
}

// A store that can't find the sandbox of a request is not a request that
// doesn't exist: a client told so would stop asking.
func TestDecisionWithoutTheSandboxRecord(t *testing.T) {
	s, st, node, id, decide := askedFor(t)
	for _, verb := range []string{"/approve", "/deny"} {
		st.breaks("GetSandbox", 1)
		s.wantFailure(503, "a", "POST", decide+verb, "")
		st.mend()
	}
	s.access(200, "a", "POST", decide+"/approve", "")
	allowed(t, s, st, node, id, "x.org", "pypi.org")
}

// A node that refuses the new policy leaves the old one on record.
func TestApprovalRefusedByTheNode(t *testing.T) {
	s, st, node, id, decide := askedFor(t)
	s.nodes.put(newNodeConn("n1", "tok", "http://127.0.0.1:1")) // nobody is there
	s.wantFailure(502, "a", "POST", decide+"/approve", "")
	allowed(t, s, st, node, id, "x.org")
	if l := s.accessList("a", "?state=pending"); len(l) != 1 {
		t.Errorf("pending: %+v", l)
	}
}

// The hosts are allowed but the decision isn't stored: the client gets an error,
// and approving again ends well, with the hosts there once.
func TestApprovalNotMarked(t *testing.T) {
	s, st, node, id, decide := askedFor(t)
	st.breaks("DecideAccessRequest", 1)
	s.wantFailure(503, "a", "POST", decide+"/approve", "")
	st.mend()
	if got := s.access(200, "a", "POST", decide+"/approve", ""); got.State != proto.AccessApproved {
		t.Errorf("%+v", got)
	}
	allowed(t, s, st, node, id, "x.org", "pypi.org")
}

// Another replica without the lock, or the end of the sandbox, gets there first.
func TestDecisionOvertaken(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
	}{{store.ErrConflict, 409}, {store.ErrNotFound, 404}} {
		s, st, node, id, decide := askedFor(t)
		st.on("DecideAccessRequest", func(int) error { return tc.err })
		s.want(tc.code, "a", "POST", decide+"/deny", "")
		allowed(t, s, st, node, id, "x.org")
	}
}

// The request is decided while this one waits for the lock: the second look
// finds that.
func TestDecisionLooksAgainUnderTheLock(t *testing.T) {
	s, st, _, _, decide := askedFor(t)
	st.on("GetAccessRequest", func(n int) error {
		if n == 2 {
			return errChaos
		}
		return nil
	})
	s.wantFailure(503, "a", "POST", decide+"/deny", "")
	st.mend()
	s.access(200, "a", "POST", decide+"/deny", "") // the lock was let go
}

func TestAccessListFailures(t *testing.T) {
	s, st, _, _, _ := askedFor(t)
	for _, q := range []string{"?sandbox=%00", "?sandbox=none"} {
		if l := s.accessList("a", q); len(l) != 0 {
			t.Errorf("%s: %+v", q, l)
		}
	}
	st.breaks("ListAccessRequests", 1)
	s.wantFailure(503, "a", "GET", "/v1/access-requests", "")
	st.mend()
	s.addKey("lim", &proto.KeyPolicy{Egress: allow("x.org", "new.org")}, "")
	mine := s.make("lim", `{"egress":{"allow_domains":["x.org"]}}`)
	s.access(201, "lim", "POST", "/v1/sandboxes/"+mine+"/access-requests", `{"hosts":["new.org"]}`)
	if l := s.accessList("lim", ""); len(l) != 1 {
		t.Fatalf("the limited key sees %+v", l)
	}
	// A list without what couldn't be looked up would look complete.
	st.breaks("GetSandbox", 1)
	s.wantFailure(503, "lim", "GET", "/v1/access-requests", "")
}

// What the tool of an agent says of a store that fails.
func TestRequestAccessToolFailures(t *testing.T) {
	s, st, _, id, _ := askedFor(t)
	for _, method := range []string{"ListAccessRequests", "CreateAccessRequest"} {
		st.breaks(method, 1)
		got, failed := s.tool("a", "/mcp", "request_access", `{"sandbox_id":"`+id+`","hosts":["new.org"]}`)
		if !failed || strings.Contains(got, "chaos") || strings.Contains(got, "Pending") {
			t.Errorf("%s: %v %s", method, failed, got)
		}
		st.mend()
	}
	for _, args := range []string{`,"hosts":[]`, `,"hosts":["pypi.org"],"why":"x"`} {
		if got, failed := s.tool("a", "/mcp", "request_access", `{"sandbox_id":"`+id+`"`+args+`}`); !failed || !strings.Contains(got, "hosts") {
			t.Errorf("%s: %v %s", args, failed, got)
		}
	}
	if l := s.accessList("a", ""); len(l) != 1 {
		t.Errorf("failed calls made requests: %+v", l)
	}
}

// A change of the policy that can't have the lock changes nothing, and lets the
// next one through.
func TestEgressLockFailures(t *testing.T) {
	s, st, node, id, _ := askedFor(t)
	path := "/v1/sandboxes/" + id + "/egress"
	st.breaks("AcquireLease", 1)
	s.wantFailure(503, "a", "PATCH", path, `{"allow_domains":["y.org"]}`)
	allowed(t, s, st, node, id, "x.org")
	st.mend()

	// A lock that can't be let go is only a warning: the change is made.
	st.breaks("ReleaseLease", 1)
	s.want(200, "a", "PATCH", path, `{"allow_domains":["y.org"]}`)
	allowed(t, s, st, node, id, "y.org")
}

// The sandbox ends between the look at it and the write.
func TestEgressOfASandboxThatEnds(t *testing.T) {
	s, st, node, id, _ := askedFor(t)
	st.on("SetSandboxEgress", func(int) error { return store.ErrNotFound })
	s.want(404, "a", "PATCH", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["y.org"]}`)
	if node.pushes != 0 {
		t.Error("the node was given a policy for a sandbox without a record")
	}
}

// The node may have taken the new policy and then broke the connection. It is
// told the old one again, and what can't be undone doesn't hide the failure.
func TestEgressThatIsUndone(t *testing.T) {
	for _, broken := range []bool{false, true} {
		s, st, node, id, _ := askedFor(t)
		node.onPush = func(n int, _ http.ResponseWriter) bool {
			if n == 1 {
				node.egress[id] = allow("y.org") // taken, and the answer is lost
				panic(http.ErrAbortHandler)
			}
			return false
		}
		if broken {
			st.breaks("SetSandboxEgress", 2) // the way back
		}
		s.wantFailure(502, "a", "PATCH", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["y.org"]}`)
		if got := node.policy(id).AllowDomains; !slices.Equal(got, []string{"x.org"}) {
			t.Errorf("the node was left with %v, which the client was told it doesn't have", got)
		}
		st.mend()
		s.want(200, "a", "PATCH", "/v1/sandboxes/"+id+"/egress", `{"allow_domains":["z.org"]}`)
		allowed(t, s, st, node, id, "z.org")
	}
}

// The preview of a private sandbox: a store that doesn't answer opens nothing,
// and doesn't tell a good token that it is a wrong one.
func TestPreviewTokenWithoutTheStore(t *testing.T) {
	st := newBadStore()
	s := newTestServer(t, st, nil)
	seen := 0
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { seen++; w.WriteHeader(204) }))
	if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: "sbt", OwnerID: "a", TemplateID: "base", NodeID: "n1", State: proto.StateRunning, PreviewAuth: "token"}); err != nil {
		t.Fatal(err)
	}
	tok := s.previewToken("sbt", 8080, s.keyID("a"))
	st.breaks("GetAPIKey", 1)
	for _, rec := range []*httptest.ResponseRecorder{s.preview("sbt", 8080, "?safepit_token="+tok, "", false), s.preview("sbt", 8080, "", tok, false)} {
		if rec.Code != 503 || rec.Header().Get("Set-Cookie") != "" || containsAny(rec.Body.String(), "chaos") {
			t.Errorf("%d %v %s", rec.Code, rec.Header(), rec.Body)
		}
	}
	if seen != 0 {
		t.Error("the sandbox got a request nobody could check")
	}
	st.mend()
	if rec := s.preview("sbt", 8080, "", tok, false); rec.Code != 204 {
		t.Errorf("once the store is back: %d", rec.Code)
	}
}

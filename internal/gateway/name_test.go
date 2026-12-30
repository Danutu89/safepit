package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *testServer) patched(key, id, body string) proto.Sandbox {
	s.t.Helper()
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(s.want(http.StatusOK, key, "PATCH", "/v1/sandboxes/"+id, body)), &sb); err != nil {
		s.t.Fatal(err)
	}
	return sb
}

func lastsAbout(t *testing.T, sb proto.Sandbox, d time.Duration) {
	t.Helper()
	if sb.ExpiresAt == nil {
		t.Fatalf("it never ends, want in %s", d)
	}
	if got := time.Until(*sb.ExpiresAt); got > d || got < d-time.Minute {
		t.Errorf("it ends in %s, want %s", got, d)
	}
}

func TestNameAndEndOfASandbox(t *testing.T) {
	st := store.NewMemory()
	s, _ := policyServer(t, st, nil)
	id := s.make("a", `{"name":"Login page"}`)
	if got := s.sandbox("a", id); got.Name != "Login page" || got.ExpiresAt != nil {
		t.Fatalf("%+v", got)
	}
	if got := s.fork("a", id); got.Name != "" {
		t.Errorf("a fork is called %q too", got.Name)
	}

	// The node has no part in it: it may be away.
	n, err := st.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	s.nodes.mu.Lock()
	nc := s.nodes.nodes["n1"]
	delete(s.nodes.nodes, "n1")
	s.nodes.mu.Unlock()
	url := n.URL
	n.URL = "http://127.0.0.1:1"
	if err := st.UpsertNode(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	got := s.patched("a", id, `{"timeout_sec":86400}`)
	lastsAbout(t, got, 24*time.Hour)
	if got.Name != "Login page" {
		t.Errorf("the name is %q now", got.Name)
	}
	if got = s.patched("a", id, `{"name":"Pagina de login ✓"}`); got.Name != "Pagina de login ✓" {
		t.Errorf("the name is %q", got.Name)
	}
	lastsAbout(t, got, 24*time.Hour)
	if got = s.patched("a", id, `{"name":"","timeout_sec":0}`); got.Name != "" || got.ExpiresAt != nil {
		t.Errorf("%+v", got)
	}
	n.URL = url
	if err := st.UpsertNode(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	s.nodes.mu.Lock()
	s.nodes.nodes["n1"] = nc
	s.nodes.mu.Unlock()

	path := "/v1/sandboxes/" + id
	long := strings.Repeat("ș", 100)
	s.patched("a", id, `{"name":"`+long+`"}`)
	for body, says := range map[string]string{
		`{"name":"` + long + `s"}`:         "name must be 1 to 100 characters on one line",
		`{"name":"  "}`:                    "name must be",
		`{"name":"a\nb"}`:                  "name must be",
		`{"name":"a\u2028b"}`:              "name must be",
		`{"name":"a\u001b[31mb"}`:          "name must be",
		`{"name":7}`:                       "must be a string",
		`{"timeout_sec":-1}`:               "timeout_sec must be ",
		`{"timeout_sec":315360001}`:        "timeout_sec must be at most 315360000",
		`{"name":"x","timeout_sec":-1}`:    "timeout_sec must be ",
		`{"name":"x","vcpus":2}`:           "in one request",
		`{"timeout_sec":9,"restart":true}`: "in one request",
	} {
		if text := s.want(http.StatusBadRequest, "a", "PATCH", path, body); !strings.Contains(text, says) {
			t.Errorf("%s: %s, want %q", body, text, says)
		}
	}
	if got := s.sandbox("a", id); got.Name != long || got.ExpiresAt != nil {
		t.Errorf("a refused change changed it: %+v", got)
	}
	s.want(http.StatusBadRequest, "a", "POST", "/v1/sandboxes", `{"name":"a\nb"}`)
	s.want(http.StatusNotFound, "b", "PATCH", path, `{"name":"mine"}`)

	sb, err := st.GetSandbox(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Second)
	if err := st.SetSandboxExpiry(t.Context(), id, &past); err != nil {
		t.Fatal(err)
	}
	s.want(http.StatusConflict, "a", "PATCH", path, `{"timeout_sec":3600}`)
	sb.State = proto.StateLost
	if err := st.UpdateSandbox(t.Context(), sb); err != nil {
		t.Fatal(err)
	}
	s.want(http.StatusGone, "a", "PATCH", path, `{"name":"x"}`)
}

// Asking again and again doesn't let a key keep a sandbox for longer.
func TestLaterEndWithinKeyPolicy(t *testing.T) {
	st := store.NewMemory()
	s, _ := policyServer(t, st, nil)
	s.addKey("k", &proto.KeyPolicy{MaxTTLSec: 7200}, "")
	s.addKey("free", &proto.KeyPolicy{}, "")
	id := s.make("k", `{"timeout_sec":600}`)
	path := "/v1/sandboxes/" + id
	lastsAbout(t, s.patched("k", id, `{"timeout_sec":7100}`), 7100*time.Second)
	for _, body := range []string{`{"timeout_sec":7300}`, `{"timeout_sec":0}`, `{"name":"x","timeout_sec":7300}`} {
		if text := s.want(http.StatusForbidden, "k", "PATCH", path, body); !strings.Contains(text, "at most 7200 seconds") {
			t.Errorf("%s: %s", body, text)
		}
	}
	got := s.sandbox("k", id)
	lastsAbout(t, got, 7100*time.Second)
	if got.Name != "" {
		t.Errorf("a refused change gave it the name %q", got.Name)
	}

	// An hour and a half later, only half an hour is left.
	sb, err := st.GetSandbox(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	c := caller{policy: &proto.KeyPolicy{MaxTTLSec: 7200}}
	then := sb.CreatedAt.Add(90 * time.Minute)
	if _, err := c.laterExpiry(sb, 1801, then); err == nil {
		t.Error("the key got half an hour and a second more")
	}
	if at, err := c.laterExpiry(sb, 1800, then); err != nil || !at.Equal(sb.CreatedAt.Add(2*time.Hour)) {
		t.Errorf("%v %v", at, err)
	}
	// The owner's own key decides otherwise.
	if got := s.patched("a", id, `{"timeout_sec":0}`); got.ExpiresAt != nil {
		t.Errorf("%+v", got)
	}
	own := s.make("free", `{}`)
	lastsAbout(t, s.patched("free", own, `{"timeout_sec":3600}`), time.Hour)
}

// The reaper takes its time over what it found: who got more time meanwhile
// keeps their sandbox. It looks again right before each destroy, so also when
// the time was moved while the destroys before that one ran.
func TestReaperSeesALaterEnd(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	var mu sync.Mutex
	var deleted []string
	last, moved := "", make(chan struct{})
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			deleted = append(deleted, path.Base(r.URL.Path))
			full := len(deleted) == reapPerNode
			if full { // all places are taken: the one that is left gets more time
				for i := range reapPerNode + 1 {
					if id := fmt.Sprint("sb", i); !slices.Contains(deleted, id) {
						last = id
					}
				}
			}
			mu.Unlock()
			if full {
				s.patched("a", last, `{"timeout_sec":86400}`)
				close(moved)
			}
			<-moved
		}
		writeJSON(w, http.StatusOK, proto.NodeSandbox{State: proto.StateRunning})
	}))
	soon := time.Now().Add(time.Hour)
	for i := range reapPerNode + 1 {
		id := fmt.Sprint("sb", i)
		s.addSandbox(id, "a")
		if err := st.SetSandboxExpiry(t.Context(), id, &soon); err != nil {
			t.Fatal(err)
		}
	}
	s.reapExpired(time.Now().Add(2 * time.Hour))
	if len(deleted) != reapPerNode || slices.Contains(deleted, last) {
		t.Errorf("deleted %v, want all but %q", deleted, last)
	}
	s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/"+last, "")
}

func TestMCPNamesASandbox(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	if sb := s.sandboxOf("a", "create_sandbox", `{"name":"Login page"}`); sb.Name != "Login page" {
		t.Errorf("%+v", sb)
	}
	if text, failed := s.tool("a", "/mcp", "list_sandboxes", `{}`); failed || !strings.Contains(text, `"name":"Login page"`) {
		t.Errorf("listed: %s", text)
	}
	if text, failed := s.tool("a", "/mcp", "create_sandbox", `{"name":"a\nb"}`); !failed || !strings.Contains(text, "name must be") {
		t.Errorf("%s", text)
	}
}

package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

func TestTemplatesAreListed(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	if err := st.UpsertTemplate(t.Context(), store.Template{ID: "mine", Name: "mine", VCPUs: 3}); err != nil {
		t.Fatal(err)
	}
	list := decode[[]proto.TemplateInfo](t, s.want(http.StatusOK, "a", "GET", "/v1/templates", ""))
	byID := map[string]proto.TemplateInfo{}
	for i, x := range list {
		byID[x.ID] = x
		if i > 0 && list[i-1].ID >= x.ID {
			t.Errorf("not in order: %s, %s", list[i-1].ID, x.ID)
		}
		if x.Default != (x.ID == "base") {
			t.Errorf("%s: default %v", x.ID, x.Default)
		}
		if (x.Description == "") != (x.ID == "mine") {
			t.Errorf("%s: description %q", x.ID, x.Description)
		}
		if len(x.Description) > 200 {
			t.Errorf("%s: a description of %d bytes", x.ID, len(x.Description))
		}
	}
	if len(list) != 8 {
		t.Errorf("%d templates: %+v", len(list), list)
	}
	for id, want := range map[string][3]int{"base": {1, 512, 4096}, "docker": {2, 4096, 20480}, "navi": {4, 8192, 40960}, "mine": {3, 512, 4096}} {
		if x := byID[id]; [3]int{x.VCPUs, x.MemoryMiB, x.DiskMiB} != want {
			t.Errorf("%s: %+v, want %v", id, x, want)
		}
	}

	s = newTestServer(t, store.NewMemory(), func(c *Config) { c.DefaultTemplate = "docker" })
	for _, x := range decode[[]proto.TemplateInfo](t, s.want(http.StatusOK, "a", "GET", "/v1/templates", "")) {
		if x.Default != (x.ID == "docker") {
			t.Errorf("with docker as the default, %s: %v", x.ID, x.Default)
		}
	}
}

func TestMe(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	s.addSandbox("sb2", "a")
	s.addSandbox("sb3", "b")
	lost, err := s.cfg.Store.GetSandbox(t.Context(), "sb2")
	if err != nil {
		t.Fatal(err)
	}
	lost.State = proto.StateLost
	if err := s.cfg.Store.UpdateSandbox(t.Context(), lost); err != nil {
		t.Fatal(err)
	}
	body := s.want(http.StatusOK, "a", "GET", "/v1/me", "")
	me := decode[proto.Me](t, body)
	if o := me.Owner; o == nil || o.Limits != (proto.OwnerLimits{}) || o.Default != nil || o.Suspended != nil || *o.InUse != (proto.OwnerInUse{Sandboxes: 1}) {
		t.Errorf("the owner: %s", body)
	}
	me.Owner = nil
	if want := (proto.Me{OwnerID: "a", KeyID: s.keyID("a"), KeyName: "test", Sandboxes: 1, Version: version.Version}); me != want {
		t.Errorf("%+v, want %+v", me, want)
	}
	if me.Limits != nil {
		t.Errorf("a key without a policy has limits: %s", body)
	}

	// With a policy: only its own sandboxes, and what it may do.
	policy, err := EncodeKeyPolicy(&proto.KeyPolicy{
		Egress: &proto.EgressPolicy{AllowDomains: []string{"github.com"}}, Secrets: []string{"gh"}, MaxConcurrent: 2, MaxTTLSec: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.Store.SetAPIKeyPolicy(t.Context(), s.keyID("a"), policy); err != nil {
		t.Fatal(err)
	}
	body = s.want(http.StatusOK, "a", "GET", "/v1/me", "")
	me = decode[proto.Me](t, body)
	if me.Sandboxes != 0 || me.Owner.InUse != nil || me.Limits == nil || me.Limits.MaxConcurrent != 2 || me.Limits.MaxTTLSec != 60 ||
		len(me.Limits.Egress.AllowDomains) != 1 || len(me.Limits.Secrets) != 1 {
		t.Errorf("%s", body)
	}
	for _, never := range []string{s.keys["a"], s.keys["a"][:12], store.HashKey(s.keys["a"]), "credentials", "hash", "prefix"} {
		if strings.Contains(body, never) {
			t.Errorf("the answer has %.12s…: %s", never, body)
		}
	}
}

// A list that is there is a list, also when it is empty.
func TestMeWithAnEgressThatAllowsNothing(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	policy, err := EncodeKeyPolicy(&proto.KeyPolicy{Egress: &proto.EgressPolicy{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.Store.SetAPIKeyPolicy(t.Context(), s.keyID("a"), policy); err != nil {
		t.Fatal(err)
	}
	if body := s.want(http.StatusOK, "a", "GET", "/v1/me", ""); !strings.Contains(body, `"allow_domains":[]`) {
		t.Error(body)
	}
}

func TestATokenOfOneSandboxCanNotDiscover(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	s.keys["token"] = decode[proto.MCPToken](t, s.want(http.StatusCreated, "a", "POST", "/v1/sandboxes/sb1/mcp-token", "")).Token
	s.want(http.StatusForbidden, "token", "GET", "/v1/me", "")
	s.want(http.StatusForbidden, "token", "GET", "/v1/templates", "")
	s.keys["none"] = "sp_none"
	s.want(http.StatusUnauthorized, "none", "GET", "/v1/me", "")
	s.want(http.StatusUnauthorized, "none", "GET", "/v1/templates", "")
}

func TestUnknownRoutesAnswerInJSON(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	do := func(method, url string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(method, url, nil)) // no key
		return rec
	}
	const api = "http://api.test.local"
	for _, c := range []struct {
		method, path string
		status       int
		allow, code  string
	}{
		{"GET", "/v1", 404, "", "not_found"},
		{"GET", "/v1/", 404, "", "not_found"},
		{"GET", "/v1/sandbox", 404, "", "not_found"},
		{"POST", "/v1/sandboxes/sb1/run", 404, "", "not_found"},
		{"PUT", "/v1/sandboxes", 405, "GET, HEAD, POST", "method_not_allowed"},
		{"POST", "/v1/templates", 405, "GET, HEAD", "method_not_allowed"},
		{"GET", "/v1/sandboxes/sb1/exec", 405, "POST", "method_not_allowed"},
		{"POST", "/v1/sandboxes/sb1/egress", 405, "GET, HEAD, PUT, PATCH", "method_not_allowed"},
	} {
		rec := do(c.method, api+c.path)
		d, ok := proto.ParseError(rec.Body.Bytes())
		if rec.Code != c.status || rec.Header().Get("Allow") != c.allow || !ok || d.Code != c.code || d.Retryable ||
			!strings.Contains(d.Message, "/openapi.json") || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%s %s: %d %v %s", c.method, c.path, rec.Code, rec.Header(), rec.Body)
		}
	}

	// The others answer as they did.
	for _, c := range []struct {
		method, url string
		status      int
		body        string
	}{
		{"GET", api + "/nothing", 404, "404 page not found\n"},
		{"GET", api + "/internal/v1/nothing", 404, "404 page not found\n"},
		{"GET", api + "/internal/v1/nodes/register", 405, "Method Not Allowed\n"},
		{"POST", api + "/llms.txt", 405, "Method Not Allowed\n"},
		{"GET", "http://80-sb1.safepit.test.local/v1/nothing", 404, `{"error":"sandbox not found"}` + "\n"},
	} {
		if rec := do(c.method, c.url); rec.Code != c.status || rec.Body.String() != c.body {
			t.Errorf("%s %s: %d %q", c.method, c.url, rec.Code, rec.Body)
		}
	}
	if rec := do("PUT", api+"/mcp"); rec.Code != 405 || rec.Header().Get("Content-Type") == "application/json" {
		t.Errorf("PUT /mcp: %d %v", rec.Code, rec.Header())
	}
}

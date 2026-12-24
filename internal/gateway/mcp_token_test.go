package gateway

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// mint makes a token for sandbox id with key; the test then knows it as name.
func (s *testServer) mint(name, key, id string) proto.MCPToken {
	s.t.Helper()
	var tok proto.MCPToken
	if err := json.Unmarshal([]byte(s.want(http.StatusCreated, key, "POST", "/v1/sandboxes/"+id+"/mcp-token", "")), &tok); err != nil {
		s.t.Fatal(err)
	}
	if tok.ID == "" || !strings.HasPrefix(tok.Token, "sp_") || tok.SandboxID != id {
		s.t.Fatalf("token: %+v", tok)
	}
	s.keys[name] = tok.Token
	return tok
}

const listTools = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

// A token opens the MCP endpoint of its sandbox, and nothing else.
func TestMCPTokenOpensOneSandbox(t *testing.T) {
	var log bytes.Buffer
	st := store.NewMemory()
	s, _ := policyServer(t, st, func(c *Config) { c.Logger = slog.New(slog.NewTextHandler(&log, nil)) })
	s.addKey("agent", &proto.KeyPolicy{}, "")
	for _, key := range []string{"a", "agent"} {
		id, other := s.make(key, `{}`), s.make(key, `{}`)
		tok := s.mint("tok", key, id)

		if text, failed := s.tool("tok", "/mcp/"+id, "get_preview_url", `{"port":80}`); failed || !strings.Contains(text, "80-"+id) {
			t.Errorf("get_preview_url: %v %q", failed, text)
		}
		s.want(http.StatusMethodNotAllowed, "tok", "GET", "/mcp/"+id, "")
		s.want(http.StatusNotFound, "tok", "POST", "/mcp/"+other, listTools)
		s.want(http.StatusNotFound, "tok", "POST", "/mcp/"+s.make("b", `{}`), listTools)

		for _, path := range []string{"/mcp", "/v1/sandboxes"} {
			s.want(http.StatusForbidden, "tok", "POST", path, listTools)
			s.want(http.StatusForbidden, "tok", "GET", path, "")
		}
		for _, req := range [][2]string{
			{"GET", ""}, {"DELETE", ""}, {"POST", "/pause"}, {"POST", "/resume"}, {"POST", "/fork"},
			{"GET", "/egress"}, {"PUT", "/egress"}, {"PATCH", "/egress"}, {"GET", "/preview/80"}, {"POST", "/mcp-token"},
			{"POST", "/exec"}, {"GET", "/status"}, {"GET", "/files?path=/a"}, {"PUT", "/files?path=/a"},
			{"DELETE", "/files?path=/a"}, {"GET", "/files/list"}, {"GET", "/procs"}, {"POST", "/procs/1/kill"},
		} {
			s.want(http.StatusForbidden, "tok", req[0], "/v1/sandboxes/"+id+req[1], "{}")
		}

		// Only its hash is kept.
		keys, err := st.ListAPIKeys(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if b := string(mustJSON(keys)); strings.Contains(b, tok.Token) || !strings.Contains(b, tok.ID) {
			t.Errorf("stored keys: the token itself %v, its id %v", strings.Contains(b, tok.Token), strings.Contains(b, tok.ID))
		}
		if strings.Contains(log.String(), tok.Token) {
			t.Error("the token is in the log")
		}
	}
}

// Whoever can't use a sandbox can't make a token for it either.
func TestMCPTokenOnlyForOwnSandboxes(t *testing.T) {
	st := store.NewMemory()
	s, _ := policyServer(t, st, nil)
	s.addKey("agent", &proto.KeyPolicy{}, "")
	id := s.make("a", `{}`)
	for _, key := range []string{"b", "agent"} {
		s.want(http.StatusNotFound, key, "POST", "/v1/sandboxes/"+id+"/mcp-token", "")
	}
	s.want(http.StatusNotFound, "a", "POST", "/v1/sandboxes/sbnone/mcp-token", "")
	if ok, err := st.MarkSandboxLost(t.Context(), id, ""); err != nil || !ok {
		t.Fatal(ok, err)
	}
	s.want(http.StatusGone, "a", "POST", "/v1/sandboxes/"+id+"/mcp-token", "")
}

// A token stops with its sandbox, with the key that made it, or alone; so do
// the preview URLs it asked for.
func TestMCPTokenEnds(t *testing.T) {
	st := store.NewMemory()
	s, _ := policyServer(t, st, nil)
	revoke := func(id string) {
		t.Helper()
		if err := st.RevokeAPIKey(t.Context(), id, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	preview := func(want int, url string) {
		t.Helper()
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", url, nil))
		if rec.Code != want {
			t.Errorf("preview: %d %s, want %d", rec.Code, rec.Body, want)
		}
	}
	previewOf := func(key, id string) string {
		t.Helper()
		url, failed := s.tool(key, "/mcp/"+id, "get_preview_url", `{"port":80}`)
		if failed {
			t.Fatal(url)
		}
		preview(http.StatusFound, url)
		return url
	}

	id := s.make("a", `{"preview_auth":"token"}`)
	one := s.mint("one", "a", id)
	s.mint("two", "a", id)
	urlA, url1, url2 := previewOf("a", id), previewOf("one", id), previewOf("two", id)

	revoke(one.ID)
	s.want(http.StatusUnauthorized, "one", "POST", "/mcp/"+id, listTools)
	preview(http.StatusUnauthorized, url1)
	s.want(http.StatusOK, "two", "POST", "/mcp/"+id, listTools)
	preview(http.StatusFound, url2)
	preview(http.StatusFound, urlA)

	revoke(s.keyID("a"))
	s.want(http.StatusUnauthorized, "two", "POST", "/mcp/"+id, listTools)
	preview(http.StatusUnauthorized, url2)

	id = s.make("b", `{}`)
	kept := s.make("b", `{}`)
	s.mint("three", "b", id)
	s.mint("four", "b", kept)
	s.want(http.StatusNoContent, "b", "DELETE", "/v1/sandboxes/"+id, "")
	s.want(http.StatusUnauthorized, "three", "POST", "/mcp/"+id, listTools)
	s.want(http.StatusOK, "four", "POST", "/mcp/"+kept, listTools)
}

// A policy set on the key later binds the tokens it made before.
func TestMCPTokenFollowsItsKey(t *testing.T) {
	st := store.NewMemory()
	s, _ := policyServer(t, st, nil)
	s.addKey("agent", nil, "")
	id, own := s.make("a", `{}`), s.make("agent", `{}`)
	s.mint("tok", "agent", id) // the key has no policy yet: any sandbox of its owner
	s.mint("mine", "agent", own)
	s.want(http.StatusOK, "tok", "POST", "/mcp/"+id, listTools)
	if err := st.SetAPIKeyPolicy(t.Context(), "keyagent", `{}`); err != nil {
		t.Fatal(err)
	}
	s.want(http.StatusNotFound, "tok", "POST", "/mcp/"+id, listTools)
	s.want(http.StatusOK, "mine", "POST", "/mcp/"+own, listTools)
}

// Tokens don't add to what their key may ask for.
func TestMCPTokenSharesTheRateLimit(t *testing.T) {
	for name, ha := range map[string]bool{"one gateway": false, "ha": true} {
		t.Run(name, func(t *testing.T) {
			// One request per 1000 seconds.
			s := newTestServer(t, store.NewMemory(), func(c *Config) { c.HA = ha; c.RateLimit = minRateLimit; c.RateBurst = 1 })
			s.addKey("tok", nil, "sb1")
			s.want(http.StatusOK, "a", "GET", "/v1/sandboxes", "")
			s.want(http.StatusTooManyRequests, "tok", "POST", "/mcp/sb1", listTools)
			s.want(http.StatusOK, "b", "GET", "/v1/sandboxes", "")
		})
	}
}

package gateway

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// previewServer has sandboxes with public and with token previews, and one that
// is lost; paths are those the node was asked for.
func previewServer(t *testing.T) (s *testServer, paths *[]string) {
	st := store.NewMemory()
	s = newTestServer(t, st, nil)
	paths = new([]string)
	s.addNode(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { *paths = append(*paths, r.URL.Path) }))
	for id, set := range map[string]func(*store.Sandbox){
		"sbpublic": func(sb *store.Sandbox) { sb.PreviewAuth = "public" },
		"sbtoken":  func(sb *store.Sandbox) { sb.PreviewAuth = "token" },
		"sblost":   func(sb *store.Sandbox) { sb.State = proto.StateLost },
	} {
		s.addSandbox(id, "a")
		sb, err := st.GetSandbox(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		set(&sb)
		if err := st.UpdateSandbox(t.Context(), sb); err != nil {
			t.Fatal(err)
		}
	}
	return s, paths
}

// preview asks for a port of a sandbox, as a WebSocket too.
func (s *testServer) preview(id string, port int, query, cookie string, ws bool) *httptest.ResponseRecorder {
	s.t.Helper()
	req := httptest.NewRequest("GET", "http://"+strconv.Itoa(port)+"-"+id+".safepit.test.local/x"+query, nil)
	if cookie != "" {
		req.Header.Set("Cookie", previewCookieName+"="+cookie)
	}
	if ws {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// Whoever has the URL of a public sandbox could otherwise make its sshd refuse
// everybody (see checkPreviewPort). The answer is one and the same, so it
// doesn't tell which sandboxes there are.
func TestPreviewRefusesSSH(t *testing.T) {
	s, paths := previewServer(t)
	tok := s.previewToken("sbtoken", 22, s.keyID("a"))
	const want = `{"error":"port 22 is for SSH and has no preview; use: sp tunnel ID 22"}` + "\n"
	for _, tc := range []struct{ name, id, query, cookie string }{
		{"public", "sbpublic", "", ""},
		{"token, without it", "sbtoken", "", ""},
		{"token, a wrong one", "sbtoken", "?safepit_token=x", ""},
		{"token, in the URL", "sbtoken", "?safepit_token=" + tok, ""},
		{"token, in the cookie", "sbtoken", "", tok},
		{"lost", "sblost", "", ""},
		{"no such sandbox", "sbnone", "", ""},
	} {
		for _, ws := range []bool{false, true} {
			rec := s.preview(tc.id, 22, tc.query, tc.cookie, ws)
			if rec.Code != http.StatusBadRequest || rec.Body.String() != want || len(rec.Header()) != 1 {
				t.Errorf("%s, WebSocket %v: %d %v %s", tc.name, ws, rec.Code, rec.Header(), rec.Body)
			}
		}
	}
	if len(*paths) != 0 {
		t.Errorf("the node was asked for %q", *paths)
	}
}

func TestPreviewURLRefusesSSH(t *testing.T) {
	s, _ := previewServer(t)
	for _, id := range []string{"sbpublic", "sbtoken"} {
		for _, port := range []string{"22", "022", "+22"} {
			if rec := s.call(t.Context(), "a", "GET", "/v1/sandboxes/"+id+"/preview/"+port, ""); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "sp tunnel") {
				t.Errorf("%s, port %s: %d %s", id, port, rec.Code, rec.Body)
			}
		}
		a := s.mcp("/mcp/"+id, mcpReq{method: "tools/call", params: `{"name":"get_preview_url","arguments":{"port":22}}`})
		if a.Result["isError"] != true || !strings.Contains(a.body, "sp tunnel") {
			t.Errorf("MCP, %s: %s", id, a.body)
		}
	}
	// Who may not see the sandbox still learns nothing else about it.
	if rec := s.call(t.Context(), "b", "GET", "/v1/sandboxes/sbpublic/preview/22", ""); rec.Code != http.StatusNotFound {
		t.Errorf("another owner: %d %s", rec.Code, rec.Body)
	}
}

// Only port 22 is refused.
func TestPreviewOfOtherPorts(t *testing.T) {
	s, paths := previewServer(t)
	for _, port := range []int{80, 2222, 3000} {
		p := strconv.Itoa(port)
		for _, ws := range []bool{false, true} {
			for id, tok := range map[string]string{"sbpublic": "", "sbtoken": s.previewToken("sbtoken", port, s.keyID("a"))} {
				*paths = nil
				rec := s.preview(id, port, "", tok, ws)
				if want := "/internal/v1/sandboxes/" + id + "/preview/" + p + "/x"; rec.Code != http.StatusOK || len(*paths) != 1 || (*paths)[0] != want {
					t.Errorf("%s, port %d, WebSocket %v: %d %s; the node was asked for %q", id, port, ws, rec.Code, rec.Body, *paths)
				}
			}
		}
		if rec := s.call(t.Context(), "a", "GET", "/v1/sandboxes/sbpublic/preview/"+p, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "://"+p+"-sbpublic.") {
			t.Errorf("URL of port %d: %d %s", port, rec.Code, rec.Body)
		}
		a := s.mcp("/mcp/sbpublic", mcpReq{method: "tools/call", params: `{"name":"get_preview_url","arguments":{"port":` + p + `}}`})
		if a.Result["isError"] == true || !strings.Contains(a.body, "://"+p+"-sbpublic.") {
			t.Errorf("MCP, port %d: %s", port, a.body)
		}
	}
}

package gateway

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

// mcpTestMeta is the _meta of a well-formed request of the stateless protocol.
const mcpTestMeta = `{"` + metaVersion + `":"` + mcpVersion + `","` + metaCapabilities + `":{}}`

// mcpReq is one POST to an MCP URL. The headers a client of the stateless
// protocol owes are derived from the body, unless header overrides them (an
// empty value drops one).
type mcpReq struct {
	method string // JSON-RPC method
	params string // without _meta
	meta   string // "" = mcpTestMeta, "-" = none
	id     string // "" = 1, "-" = none
	header map[string]string
}

type mcpAnswer struct {
	status int
	header http.Header
	body   string
	ID     json.RawMessage `json:"id"`
	Result map[string]any  `json:"result"`
	Error  *struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	} `json:"error"`
}

func (a mcpAnswer) code() int {
	if a.Error == nil {
		return 0
	}
	return a.Error.Code
}

func (s *testServer) mcp(path string, q mcpReq) mcpAnswer {
	s.t.Helper()
	params := map[string]json.RawMessage{}
	if q.params != "" {
		if err := json.Unmarshal([]byte(q.params), &params); err != nil {
			s.t.Fatal(err)
		}
	}
	header := map[string]string{}
	if q.meta != "-" {
		if q.meta == "" {
			q.meta = mcpTestMeta
		}
		params["_meta"] = json.RawMessage(q.meta)
		header["MCP-Protocol-Version"] = mcpVersion
		header["Mcp-Method"] = q.method
		var name string
		if json.Unmarshal(params["name"], &name); name != "" {
			header["Mcp-Name"] = name
		}
	}
	for k, v := range q.header {
		header[k] = v
	}
	msg := map[string]any{"jsonrpc": "2.0", "method": q.method, "params": params}
	switch q.id {
	case "":
		msg["id"] = 1
	case "-":
	default:
		msg["id"] = json.RawMessage(q.id)
	}
	return s.mcpSend("POST", path, string(mustJSON(msg)), header)
}

func (s *testServer) mcpSend(method, path, body string, header map[string]string) mcpAnswer {
	s.t.Helper()
	req := httptest.NewRequest(method, "http://api.test.local"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.keys["a"])
	for k, v := range header {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	a := mcpAnswer{status: rec.Code, header: rec.Header(), body: rec.Body.String()}
	if strings.Contains(a.body, `"jsonrpc"`) {
		if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
			s.t.Fatalf("%v: %s", err, a.body)
		}
	}
	return a
}

func newMCPServer(t *testing.T) *testServer {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	return s
}

func TestMCPStateless(t *testing.T) {
	s := newMCPServer(t)
	// checkResult looks at what every result of the stateless protocol has.
	checkResult := func(t *testing.T, a mcpAnswer, cacheable bool) {
		t.Helper()
		if a.status != http.StatusOK || a.Error != nil || a.Result["resultType"] != "complete" {
			t.Fatalf("%d %s", a.status, a.body)
		}
		info, _ := a.Result["_meta"].(map[string]any)[metaServerInfo].(map[string]any)
		if info["name"] != "safepit" || info["version"] != version.Version {
			t.Errorf("server info: %v", info)
		}
		if _, ok := a.Result["ttlMs"].(float64); ok != cacheable {
			t.Errorf("ttlMs in the result: %v, want %v", ok, cacheable)
		}
		if cacheable && a.Result["cacheScope"] != "private" {
			t.Errorf("cacheScope: %v", a.Result["cacheScope"])
		}
		if v := a.header.Values("Mcp-Session-Id"); len(v) > 0 {
			t.Errorf("a session was opened: %v", v)
		}
	}

	t.Run("discover", func(t *testing.T) {
		a := s.mcp("/mcp/sb1", mcpReq{method: "server/discover"})
		checkResult(t, a, true)
		if !reflect.DeepEqual(a.Result["supportedVersions"], []any{mcpVersion}) {
			t.Errorf("supportedVersions: %v", a.Result["supportedVersions"])
		}
		if c, _ := a.Result["capabilities"].(map[string]any); c["tools"] == nil {
			t.Errorf("capabilities: %v", a.Result["capabilities"])
		}
	})
	t.Run("list without anything before it", func(t *testing.T) {
		a := s.mcp("/mcp/sb1", mcpReq{method: "tools/list", id: `"x"`})
		checkResult(t, a, true)
		if string(a.ID) != `"x"` {
			t.Errorf("id: %s", a.ID)
		}
		var names []string
		for _, tl := range a.Result["tools"].([]any) {
			names = append(names, tl.(map[string]any)["name"].(string))
		}
		if want := []string{"exec", "job", "read_file", "write_file", "edit_file", "list_files", "get_preview_url",
			"desktop_screenshot", "desktop_click", "desktop_type", "desktop_press", "desktop_scroll", "desktop_open", "request_access"}; !reflect.DeepEqual(names, want) {
			t.Errorf("tools: %v", names)
		}
	})
	t.Run("call", func(t *testing.T) {
		q := mcpReq{method: "tools/call", params: `{"name":"get_preview_url","arguments":{"port":3000}}`}
		a := s.mcp("/mcp/sb1", q)
		checkResult(t, a, false)
		if a.Result["isError"] != false || !strings.Contains(a.body, "3000-sb1.") {
			t.Errorf("%s", a.body)
		}
		q.header = map[string]string{"Mcp-Name": "=?base64?" + base64.StdEncoding.EncodeToString([]byte("get_preview_url")) + "?="}
		checkResult(t, s.mcp("/mcp/sb1", q), false)
	})
	t.Run("wrong arguments are the tool's answer", func(t *testing.T) {
		for _, params := range []string{
			`{"name":"exec","arguments":{}}`,
			`{"name":"exec"}`,
			`{"name":"exec","arguments":{"command":7}}`,
			`{"name":"get_preview_url","arguments":{"port":0}}`,
		} {
			a := s.mcp("/mcp/sb1", mcpReq{method: "tools/call", params: params})
			checkResult(t, a, false)
			if a.Result["isError"] != true {
				t.Errorf("%s: %s", params, a.body)
			}
		}
	})
	t.Run("a session id means nothing", func(t *testing.T) {
		checkResult(t, s.mcp("/mcp/sb1", mcpReq{method: "tools/list", header: map[string]string{"Mcp-Session-Id": "gone"}}), true)
	})
	t.Run("notification", func(t *testing.T) {
		if a := s.mcp("/mcp/sb1", mcpReq{method: "notifications/cancelled", id: "-"}); a.status != http.StatusAccepted || a.body != "" {
			t.Errorf("%d %q", a.status, a.body)
		}
	})
}

func TestMCPStatelessRefusals(t *testing.T) {
	s := newMCPServer(t)
	const call = `{"name":"get_preview_url","arguments":{"port":3000}}`
	h := func(k, v string) map[string]string { return map[string]string{k: v} }
	for name, tc := range map[string]struct {
		q      mcpReq
		status int
		code   int
	}{
		"no version header":       {mcpReq{method: "tools/list", header: h("MCP-Protocol-Version", "")}, 400, rpcHeaderMismatch},
		"other version header":    {mcpReq{method: "tools/list", header: h("MCP-Protocol-Version", "2025-06-18")}, 400, rpcHeaderMismatch},
		"no method header":        {mcpReq{method: "tools/list", header: h("Mcp-Method", "")}, 400, rpcHeaderMismatch},
		"other method header":     {mcpReq{method: "tools/call", params: call, header: h("Mcp-Method", "tools/list")}, 400, rpcHeaderMismatch},
		"method header case":      {mcpReq{method: "tools/list", header: h("Mcp-Method", "Tools/List")}, 400, rpcHeaderMismatch},
		"no name header":          {mcpReq{method: "tools/call", params: call, header: h("Mcp-Name", "")}, 400, rpcHeaderMismatch},
		"other name header":       {mcpReq{method: "tools/call", params: call, header: h("Mcp-Name", "read_file")}, 400, rpcHeaderMismatch},
		"broken base64 name":      {mcpReq{method: "tools/call", params: call, header: h("Mcp-Name", "=?base64?%%?=")}, 400, rpcHeaderMismatch},
		"unterminated base64":     {mcpReq{method: "tools/call", params: call, header: h("Mcp-Name", "=?base64?Z2V0")}, 400, rpcHeaderMismatch},
		"no capabilities":         {mcpReq{method: "tools/list", meta: `{"` + metaVersion + `":"` + mcpVersion + `"}`}, 400, rpcInvalidParams},
		"capabilities not object": {mcpReq{method: "tools/list", meta: `{"` + metaVersion + `":"` + mcpVersion + `","` + metaCapabilities + `":null}`}, 400, rpcInvalidParams},
		"no version in the body":  {mcpReq{method: "tools/list", meta: `{"` + metaCapabilities + `":{}}`}, 400, rpcInvalidParams},
		"version not a string":    {mcpReq{method: "tools/list", meta: `{"` + metaVersion + `":7,"` + metaCapabilities + `":{}}`}, 400, rpcInvalidParams},
		"discover without _meta":  {mcpReq{method: "server/discover", meta: "-"}, 400, rpcInvalidParams},
		"null id":                 {mcpReq{method: "tools/list", id: "null"}, 400, rpcInvalidRequest},
		"object id":               {mcpReq{method: "tools/list", id: `{}`}, 400, rpcInvalidRequest},
		"unknown method":          {mcpReq{method: "resources/list"}, 404, rpcMethodNotFound},
		"initialize is gone":      {mcpReq{method: "initialize"}, 404, rpcMethodNotFound},
		"ping is gone":            {mcpReq{method: "ping"}, 404, rpcMethodNotFound},
		"unknown tool":            {mcpReq{method: "tools/call", params: `{"name":"set_firewall","arguments":{}}`}, 200, rpcInvalidParams},
	} {
		t.Run(name, func(t *testing.T) {
			a := s.mcp("/mcp/sb1", tc.q)
			if a.status != tc.status || a.code() != tc.code || a.Result != nil {
				t.Errorf("%d %s, want %d with %d", a.status, a.body, tc.status, tc.code)
			}
		})
	}

	t.Run("future version", func(t *testing.T) {
		const v = "2099-01-01"
		a := s.mcp("/mcp/sb1", mcpReq{
			method: "tools/list", meta: `{"` + metaVersion + `":"` + v + `","` + metaCapabilities + `":{}}`,
			header: h("MCP-Protocol-Version", v),
		})
		want := map[string]any{"supported": []any{mcpVersion}, "requested": v}
		if a.status != 400 || a.code() != rpcUnsupportedVersion || !reflect.DeepEqual(a.Error.Data, want) {
			t.Errorf("%d %s", a.status, a.body)
		}
	})
	t.Run("a header sent twice", func(t *testing.T) {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":` + mcpTestMeta + `}}`
		req := httptest.NewRequest("POST", "http://api.test.local/mcp/sb1", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+s.keys["a"])
		req.Header.Set("MCP-Protocol-Version", mcpVersion)
		req.Header["Mcp-Method"] = []string{"tools/list", "tools/call"}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "-32020") {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	})
	t.Run("not JSON", func(t *testing.T) {
		a := s.mcpSend("POST", "/mcp/sb1", "{", h("MCP-Protocol-Version", mcpVersion))
		if a.status != 400 || a.code() != rpcParseError {
			t.Errorf("%d %s", a.status, a.body)
		}
	})
}

// Clients from before 2026-07-28 keep working, with or without a handshake.
func TestMCPLegacy(t *testing.T) {
	s := newMCPServer(t)
	for asked, want := range map[string]string{
		"2025-11-25": "2025-11-25", "2025-06-18": "2025-06-18", "2025-03-26": "2025-03-26", "2024-11-05": "2024-11-05",
		"2023-01-01": mcpLegacyDefault, mcpVersion: mcpLegacyDefault, "": mcpLegacyDefault,
	} {
		a := s.mcp("/mcp/sb1", mcpReq{method: "initialize", meta: "-", params: `{"protocolVersion":"` + asked + `"}`})
		if a.status != 200 || a.Result["protocolVersion"] != want {
			t.Errorf("initialize %q: %d %s, want %s", asked, a.status, a.body, want)
		}
		if a.header.Get("Mcp-Session-Id") != "" {
			t.Errorf("initialize %q opened a session", asked)
		}
	}
	for _, version := range []string{"", "2025-06-18"} {
		header := map[string]string{"MCP-Protocol-Version": version}
		a := s.mcp("/mcp/sb1", mcpReq{method: "tools/list", meta: "-", header: header})
		if a.status != 200 || a.Result["tools"] == nil || a.Result["resultType"] != nil {
			t.Errorf("version %q: tools/list: %d %s", version, a.status, a.body)
		}
		a = s.mcp("/mcp/sb1", mcpReq{method: "tools/call", meta: "-", params: `{"name":"get_preview_url","arguments":{"port":3000}}`, header: header})
		if a.status != 200 || a.Result["isError"] != false {
			t.Errorf("version %q: tools/call: %d %s", version, a.status, a.body)
		}
		if a = s.mcp("/mcp/sb1", mcpReq{method: "ping", meta: "-", header: header}); a.status != 200 || a.Error != nil {
			t.Errorf("version %q: ping: %d %s", version, a.status, a.body)
		}
		if a = s.mcp("/mcp/sb1", mcpReq{method: "nope", meta: "-", header: header}); a.status != 200 || a.code() != rpcMethodNotFound {
			t.Errorf("version %q: unknown method: %d %s", version, a.status, a.body)
		}
	}
	// A _meta that isn't about the protocol (a progress token) changes nothing.
	if a := s.mcp("/mcp/sb1", mcpReq{method: "tools/list", meta: `{"progressToken":1}`, header: map[string]string{"MCP-Protocol-Version": "", "Mcp-Method": ""}}); a.status != 200 || a.Error != nil {
		t.Errorf("progress token: %d %s", a.status, a.body)
	}
}

func TestMCPNoStream(t *testing.T) {
	s := newMCPServer(t)
	for _, method := range []string{"GET", "DELETE"} {
		a := s.mcpSend(method, "/mcp/sb1", "", nil)
		if a.status != http.StatusMethodNotAllowed || a.header.Get("Allow") != "POST" {
			t.Errorf("%s: %d Allow %q", method, a.status, a.header.Get("Allow"))
		}
	}
}

func TestMCPOrigin(t *testing.T) {
	s := newMCPServer(t)
	for origin, want := range map[string]int{
		"":                            200,
		"http://api.test.local":       200,
		"https://API.test.local:443":  200,
		"http://api.test.local:8080":  403,
		"https://evil.example":        403,
		"https://api.test.local.evil": 403,
		"http://3000-sb1.test.local":  403,
		"null":                        403,
		"file://":                     403,
		"chrome-extension://abc":      403,
	} {
		a := s.mcp("/mcp/sb1", mcpReq{method: "tools/list", header: map[string]string{"Origin": origin}})
		if a.status != want {
			t.Errorf("Origin %q: %d, want %d: %s", origin, a.status, want, a.body)
		}
	}
	// It is refused before the key is looked at.
	s.keys["a"] = "sp_wrong"
	if a := s.mcp("/mcp/sb1", mcpReq{method: "tools/list", header: map[string]string{"Origin": "https://evil.example"}}); a.status != 403 {
		t.Errorf("wrong key from another site: %d", a.status)
	}
	if a := s.mcp("/mcp/sb1", mcpReq{method: "tools/list"}); a.status != 401 {
		t.Errorf("wrong key: %d", a.status)
	}
}

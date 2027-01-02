package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/telemetry"
	"github.com/Danutu89/safepit/internal/version"
)

// The MCP transport: JSON-RPC 2.0 over Streamable HTTP, one JSON answer per
// POST. Nothing is kept between requests, so any replica answers any of them.
//
// Two kinds of clients use the same URL. Since 2026-07-28 every request says in
// params._meta which protocol it speaks. Older clients open with "initialize"
// instead; it is answered, but nothing depends on it. Its answer has a session
// id, only to know the name of the client later (attribution.go).

const (
	mcpVersion       = "2026-07-28"
	mcpLegacyDefault = "2025-11-25" // for a client that asks for a version not known here
)

var mcpLegacyVersions = []string{mcpLegacyDefault, "2025-06-18", "2025-03-26", "2024-11-05"}

const (
	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaClientInfo   = "io.modelcontextprotocol/clientInfo"
	metaServerInfo   = "io.modelcontextprotocol/serverInfo"
)

const (
	rpcParseError         = -32700
	rpcInvalidRequest     = -32600
	rpcMethodNotFound     = -32601
	rpcInvalidParams      = -32602
	rpcHeaderMismatch     = -32020
	rpcUnsupportedVersion = -32022
)

const (
	mcpMaxBody = 8 << 20
	mcpListTTL = 5 * 60 * 1000 // ms a client may keep the list of tools
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// mcpEndpoint is what one MCP URL offers.
type mcpEndpoint struct {
	instructions string
	tools        []mcpTool
	// call runs one of tools and returns its answer and whether it failed.
	call func(r *http.Request, name string, args json.RawMessage) (content []mcpContent, failed bool)
	// opened, if set, is told that a client starts a session: calls are
	// likely to follow.
	opened func()
}

// checkedCall is call for arguments that the tool takes; others are its answer.
func (e mcpEndpoint) checkedCall(r *http.Request, name string, args json.RawMessage) ([]mcpContent, bool) {
	for _, t := range e.tools {
		if t.Name == name {
			if wrong := checkArgs(t, args); wrong != "" {
				return textContent(wrong), true
			}
		}
	}
	return e.call(r, name, args)
}

func (e mcpEndpoint) has(tool string) bool {
	return slices.ContainsFunc(e.tools, func(t mcpTool) bool { return t.Name == tool })
}

// mcpRoute guards an MCP URL. A browser names the page a request comes from;
// one served by another host has no business here (DNS rebinding). bound is that of authedFor.
func (s *Server) mcpRoute(bound bool, h http.HandlerFunc) http.Handler {
	next := s.authedFor(bound, h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Values("Origin"); len(o) > 1 || len(o) == 1 && !sameOrigin(o[0], r.Host) {
			s.writeErr(w, r, &apiError{code: http.StatusForbidden, msg: "requests from other sites are not allowed"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sameOrigin compares hosts only: behind a proxy the gateway doesn't know the
// scheme the client used.
func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	port := map[string]string{"http": ":80", "https": ":443"}[u.Scheme]
	if port == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSuffix(u.Host, port), strings.TrimSuffix(host, port))
}

// mcpNoStream answers GET and DELETE: there is no stream to open, and nothing
// is kept of a session that could end.
func (s *Server) mcpNoStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "POST")
	s.writeErr(w, r, &apiError{code: http.StatusMethodNotAllowed, msg: "this MCP server takes only POST: it keeps no sessions and opens no streams"})
}

func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request, ep mcpEndpoint) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpMaxBody))
	if err != nil {
		if tooLarge := bodyTooLarge(err); tooLarge != nil {
			err = tooLarge
		} else {
			err = &apiError{code: http.StatusBadRequest, msg: "could not read the request body"}
		}
		s.writeErr(w, r, err)
		return
	}
	resp := rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null")}
	fail := func(status int, e *rpcError) {
		resp.Error = e
		writeJSON(w, status, resp)
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil || req.JSONRPC != "2.0" {
		status := http.StatusOK // what older clients get
		if r.Header.Get("MCP-Protocol-Version") == mcpVersion {
			status = http.StatusBadRequest
		}
		fail(status, &rpcError{Code: rpcParseError, Message: "parse error (batches are not supported)"})
		return
	}
	if len(req.ID) == 0 { // notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp.ID = req.ID
	modern, rerr := mcpEra(r.Header, req)
	if rerr != nil {
		fail(http.StatusBadRequest, rerr)
		return
	}
	r = s.fromMCP(w, r, req, modern)

	if ep.opened != nil && (req.Method == "initialize" && !modern || req.Method == "server/discover") {
		ep.opened()
	}
	if req.Method == "initialize" && !modern || req.Method == "server/discover" {
		s.active(r, proto.KeyActivity{Type: proto.ActivityConnect, SandboxID: r.PathValue("id"), OK: true})
	}
	switch {
	case req.Method == "initialize" && !modern:
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		if !slices.Contains(mcpLegacyVersions, p.ProtocolVersion) {
			p.ProtocolVersion = mcpLegacyDefault
		}
		resp.Result = map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      mcpServerInfo(),
			"instructions":    ep.instructions,
		}
	case req.Method == "ping" && !modern:
		resp.Result = map[string]any{}
	case req.Method == "server/discover":
		resp.Result = mcpCacheable(map[string]any{
			"supportedVersions": []string{mcpVersion},
			"capabilities":      map[string]any{"tools": map[string]any{}},
			"instructions":      ep.instructions,
		})
	case req.Method == "tools/list":
		res := map[string]any{"tools": ep.tools}
		if modern {
			mcpCacheable(res)
		}
		resp.Result = res
	case req.Method == "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			fail(http.StatusOK, &rpcError{Code: rpcInvalidParams, Message: "invalid params"})
			return
		}
		if !ep.has(p.Name) {
			fail(http.StatusOK, &rpcError{Code: rpcInvalidParams, Message: "unknown tool: " + p.Name})
			return
		}
		// The name of the tool, never its arguments or what it answers.
		ctx, span := telemetry.Start(r.Context(), "mcp tools/call "+p.Name, telemetry.String("mcp.method.name", req.Method), telemetry.String("gen_ai.tool.name", p.Name))
		content, failed := ep.checkedCall(r.WithContext(ctx), p.Name, p.Arguments)
		span.Set(telemetry.Bool("safepit.mcp.is_error", failed))
		if failed {
			span.SetStatus(true, "the tool answered with an error")
		}
		span.End()
		s.active(r, proto.KeyActivity{Type: proto.ActivityToolCall, Tool: p.Name, SandboxID: calledSandbox(r, p.Arguments, content, failed), OK: !failed})
		res := map[string]any{
			"content": content,
			"isError": failed,
		}
		if modern {
			mcpComplete(res)
		}
		resp.Result = res
	default:
		status := http.StatusOK
		if modern {
			status = http.StatusNotFound
		}
		fail(status, &rpcError{Code: rpcMethodNotFound, Message: "method not found: " + req.Method})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func mcpServerInfo() map[string]any {
	return map[string]any{"name": "safepit", "version": version.Version}
}

// mcpComplete adds what every result carries since 2026-07-28.
func mcpComplete(res map[string]any) map[string]any {
	res["resultType"] = "complete"
	res["_meta"] = map[string]any{metaServerInfo: mcpServerInfo()}
	return res
}

// mcpCacheable is mcpComplete for the results a client may keep, for itself.
func mcpCacheable(res map[string]any) map[string]any {
	res["ttlMs"], res["cacheScope"] = mcpListTTL, "private"
	return mcpComplete(res)
}

// mcpEra tells whether req is of the stateless protocol, and if so checks what
// that one asks of every request. The headers must say what the body says:
// a proxy in front may have decided by them.
func mcpEra(h http.Header, req rpcRequest) (modern bool, _ *rpcError) {
	var p struct {
		Name string                     `json:"name"`
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	paramsErr := json.Unmarshal(req.Params, &p)
	raw, inBody := p.Meta[metaVersion]
	inHeader := h.Get("MCP-Protocol-Version")
	if !inBody && req.Method != "server/discover" &&
		(req.Method == "initialize" || inHeader == "" || slices.Contains(mcpLegacyVersions, inHeader)) {
		return false, nil
	}

	if !inBody {
		if inHeader != "" && inHeader != mcpVersion {
			return true, mcpUnsupported(inHeader)
		}
		return true, &rpcError{Code: rpcInvalidParams, Message: "params._meta must have " + metaVersion}
	}
	var version string
	if err := json.Unmarshal(raw, &version); err != nil || version == "" {
		return true, &rpcError{Code: rpcInvalidParams, Message: metaVersion + " must be a string"}
	}
	if err := mcpHeader(h, "MCP-Protocol-Version", version); err != nil {
		return true, err
	}
	if version != mcpVersion {
		return true, mcpUnsupported(version)
	}
	if paramsErr != nil {
		return true, &rpcError{Code: rpcInvalidParams, Message: "invalid params"}
	}
	if c := bytes.TrimSpace(p.Meta[metaCapabilities]); len(c) == 0 || c[0] != '{' {
		return true, &rpcError{Code: rpcInvalidParams, Message: "params._meta must have " + metaCapabilities + ", an object"}
	}
	if id := req.ID[0]; id != '"' && id != '-' && (id < '0' || id > '9') {
		return true, &rpcError{Code: rpcInvalidRequest, Message: "id must be a string or an integer"}
	}
	if err := mcpHeader(h, "Mcp-Method", req.Method); err != nil {
		return true, err
	}
	if req.Method == "tools/call" {
		if err := mcpHeader(h, "Mcp-Name", p.Name); err != nil {
			return true, err
		}
	}
	return true, nil
}

func mcpUnsupported(requested string) *rpcError {
	return &rpcError{
		Code:    rpcUnsupportedVersion,
		Message: "Unsupported protocol version",
		Data:    map[string]any{"supported": []string{mcpVersion}, "requested": requested},
	}
}

// mcpHeader checks that the header name is there once and says want.
func mcpHeader(h http.Header, name, want string) *rpcError {
	vs := h.Values(name)
	if len(vs) != 1 {
		return &rpcError{Code: rpcHeaderMismatch, Message: "Header mismatch: " + name + " must be sent exactly once"}
	}
	got, err := vs[0], error(nil)
	if name == "Mcp-Name" {
		got, err = mcpHeaderValue(got)
	}
	if err != nil || got != want {
		return &rpcError{Code: rpcHeaderMismatch, Message: fmt.Sprintf("Header mismatch: %s header value %q does not match body value %q", name, vs[0], want)}
	}
	return nil
}

// mcpHeaderValue decodes a value sent as =?base64?…?= because a header can't
// carry it as it is.
func mcpHeaderValue(v string) (string, error) {
	enc, ok := strings.CutPrefix(v, "=?base64?")
	if !ok {
		return v, nil
	}
	enc, ok = strings.CutSuffix(enc, "?=")
	if !ok {
		return "", errors.New("unterminated base64 value")
	}
	b, err := base64.StdEncoding.DecodeString(enc)
	return string(b), err
}

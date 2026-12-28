package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// /mcp: the agent makes, uses and stops sandboxes by itself, within the policy
// of its API key.
//
// No tool here changes network access, credentials or limits, and none shows
// the egress policy, a credential or a secret; none may be added: the agent can
// be talked into anything by what it reads. What an agent may learn is which
// hosts were blocked in its own sandbox (the note exec adds), and it may ask
// for more with request_access, which changes nothing until a human approves
// it outside MCP (mcp_access.go, access.go).

var mcpLifecycleTools = []mcpTool{
	{
		Name: "create_sandbox",
		Description: "Start a new sandbox: a disposable Linux computer. Returns its sandbox_id, which the other tools take. " +
			"It keeps its files and processes until stop_sandbox, until expires_at if there is one, or until it stays unused for idle_delete_sec; keep a copy of what must outlive it. " +
			"Unused for idle_pause_sec it is only paused, and the next call wakes it. Network access is set by the owner of the API key and can't be changed from here.",
		InputSchema: strictObj(map[string]any{
			"template":    str("Template to start from (default: the server's)"),
			"timeout_sec": map[string]any{"type": "integer", "minimum": 1, "description": "Delete it after this many seconds, used or not (default: the API key's limit, or never)"},
			"metadata":    metadataSchema("Labels to recognize it by in list_sandboxes"),
		}),
		Annotations: map[string]bool{"destructiveHint": false},
	},
	{
		Name:        "list_sandboxes",
		Description: "List the sandboxes this API key may use, with their sandbox_id, state and metadata. Look here before creating another one.",
		InputSchema: strictObj(map[string]any{}),
		Annotations: map[string]bool{"readOnlyHint": true},
	},
	{
		Name:        "fork_sandbox",
		Description: "Copy a sandbox as it is now, files and state, into a new one. Returns the copy; the original is unchanged. Use it to try something risky or several ways at once.",
		InputSchema: strictObj(map[string]any{
			"sandbox_id": str("Sandbox to copy"),
			"metadata":   metadataSchema("Labels of the copy (default: those of the original)"),
		}, "sandbox_id"),
		Annotations: map[string]bool{"destructiveHint": false},
	},
	{
		Name:        "stop_sandbox",
		Description: "Delete a sandbox for good, with all its files. Call it when the work is done.",
		InputSchema: strictObj(map[string]any{"sandbox_id": str("Sandbox to delete")}, "sandbox_id"),
		Annotations: map[string]bool{"destructiveHint": true},
	},
}

// mcpGlobalTools are the tools of /mcp: the above, and those of /mcp/{id} with
// the sandbox as an argument.
var mcpGlobalTools = func() []mcpTool {
	tools := slices.Clone(mcpLifecycleTools)
	for _, t := range mcpTools {
		props := maps.Clone(t.InputSchema["properties"].(map[string]any))
		props["sandbox_id"] = str("Sandbox to act on, from create_sandbox or list_sandboxes")
		required, _ := t.InputSchema["required"].([]string)
		t.InputSchema = obj(props, append([]string{"sandbox_id"}, required...)...)
		tools = append(tools, t)
	}
	return tools
}()

// strictObj is obj for a tool that refuses arguments it doesn't know.
func strictObj(props map[string]any, required ...string) map[string]any {
	s := obj(props, required...)
	s["additionalProperties"] = false
	return s
}

func metadataSchema(desc string) map[string]any {
	return map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": desc}
}

func (s *Server) handleGlobalMCP(w http.ResponseWriter, r *http.Request) {
	s.serveMCP(w, r, mcpEndpoint{
		instructions: "Disposable Linux computers to run commands and edit files in. Call create_sandbox once, pass its sandbox_id to the other tools, " +
			"and call stop_sandbox when the work is done. Files and processes persist between calls.",
		tools: mcpGlobalTools,
		call: func(r *http.Request, name string, args json.RawMessage) ([]mcpContent, bool) {
			content, failed, err := s.globalTool(r, name, args)
			if err != nil {
				return textContent(s.toolErr(r, err)), true
			}
			return content, failed
		},
	})
}

// toolErr is what a tool says about err: the words REST would use, and what the
// agent can do about it.
func (s *Server) toolErr(r *http.Request, err error) string {
	code, shown := s.errorAnswer(r, err)
	if code == http.StatusTooManyRequests { // a quota: rates are limited before any tool
		return shown.Error() + "; stop_sandbox one that is no longer needed, or use one from list_sandboxes"
	}
	return shown.Error()
}

// globalTool runs one of mcpGlobalTools for the caller of r. Every call finds
// its sandbox again and checks that the caller may use it.
func (s *Server) globalTool(r *http.Request, name string, raw json.RawMessage) (content []mcpContent, failed bool, err error) {
	if slices.ContainsFunc(mcpLifecycleTools, func(t mcpTool) bool { return t.Name == name }) {
		text, failed, err := s.lifecycleTool(r, name, raw)
		return textContent(text), failed, err
	}
	var a struct {
		SandboxID string `json:"sandbox_id"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return textContent("invalid arguments: " + err.Error()), true, nil
		}
	}
	if a.SandboxID == "" {
		return textContent("sandbox_id is required"), true, nil
	}
	sb, nc, err := s.findSandbox(r.Context(), callerOf(r), a.SandboxID)
	if err != nil {
		return nil, true, err
	}
	content, failed = s.toolOf(r, sb, nc, name, raw)
	return content, failed, nil
}

// lifecycleTool runs one of mcpLifecycleTools.
func (s *Server) lifecycleTool(r *http.Request, name string, raw json.RawMessage) (text string, failed bool, err error) {
	c := callerOf(r)
	switch name {
	case "create_sandbox":
		var a struct {
			Template   string            `json:"template"`
			TimeoutSec int               `json:"timeout_sec"`
			Metadata   map[string]string `json:"metadata"`
		}
		if err := strictArgs(raw, &a); err != nil {
			return "create_sandbox: " + err.Error() + ". It takes only template, timeout_sec and metadata; everything else is set by the owner of the API key", true, nil
		}
		ctx, cancel := context.WithTimeout(r.Context(), createTimeout)
		defer cancel()
		sb, err := s.create(ctx, c, proto.CreateSandboxRequest{Template: a.Template, TimeoutSec: a.TimeoutSec, Metadata: a.Metadata})
		if err != nil {
			return "", true, err
		}
		return toolJSON(toMCP(sb)), false, nil
	case "list_sandboxes":
		if err := strictArgs(raw, &struct{}{}); err != nil {
			return "list_sandboxes: " + err.Error(), true, nil
		}
		list, err := s.listSandboxes(r.Context(), c)
		if err != nil {
			return "", true, s.storeErr(err)
		}
		out := make([]mcpSandbox, 0, len(list))
		for _, sb := range list {
			out = append(out, toMCP(sb))
		}
		return toolJSON(map[string]any{"sandboxes": out}), false, nil
	case "fork_sandbox":
		var a struct {
			SandboxID string            `json:"sandbox_id"`
			Metadata  map[string]string `json:"metadata"`
		}
		if err := strictArgs(raw, &a); err != nil {
			return "fork_sandbox: " + err.Error(), true, nil
		}
		if a.SandboxID == "" {
			return "sandbox_id is required", true, nil
		}
		ctx, cancel := context.WithTimeout(r.Context(), createTimeout)
		defer cancel()
		sb, nc, err := s.findSandbox(ctx, c, a.SandboxID)
		if err != nil {
			return "", true, err
		}
		child, err := s.fork(ctx, c, sb, nc, proto.ForkRequest{Metadata: a.Metadata})
		if err != nil {
			return "", true, err
		}
		return toolJSON(toMCP(child)), false, nil
	case "stop_sandbox":
		var a struct {
			SandboxID string `json:"sandbox_id"`
		}
		if err := strictArgs(raw, &a); err != nil {
			return "stop_sandbox: " + err.Error(), true, nil
		}
		if a.SandboxID == "" {
			return "sandbox_id is required", true, nil
		}
		if err := s.remove(r.Context(), c, a.SandboxID); err != nil {
			return "", true, err
		}
		return "sandbox " + a.SandboxID + " deleted", false, nil
	}
	return "unknown tool: " + name, true, nil
}

// strictArgs decodes the arguments of a tool and refuses those it doesn't know.
func strictArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// mcpSandbox is a sandbox as the tools show it.
type mcpSandbox struct {
	SandboxID string            `json:"sandbox_id"`
	State     string            `json:"state"`
	Template  string            `json:"template"`
	ParentID  string            `json:"parent_id,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	ExpiresAt *time.Time        `json:"expires_at,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	proto.IdleLimits
}

func toMCP(sb store.Sandbox) mcpSandbox {
	return mcpSandbox{
		SandboxID: sb.ID, State: sb.State, Template: sb.TemplateID, ParentID: sb.ParentID,
		CreatedAt: sb.CreatedAt, ExpiresAt: sb.ExpiresAt, Metadata: sb.Metadata, IdleLimits: idleLimits(sb),
	}
}

func toolJSON(v any) string {
	b, _ := json.Marshal(v) // only strings, numbers and times
	return string(b)
}

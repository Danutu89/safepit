package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
// be talked into anything by what it reads. The size of a sandbox is no such
// thing: it holds within the limits of the owner, as over REST. What an agent may learn is which
// hosts were blocked in its own sandbox (the note exec adds), and it may ask
// for more with request_access, which changes nothing until a human approves
// it outside MCP (mcp_access.go, access.go).

var mcpLifecycleTools = []mcpTool{
	{
		Name: "create_sandbox",
		Description: "Start a disposable Linux computer. Returns the sandbox_id the other tools take. " +
			"Files and processes stay until stop_sandbox, expires_at, or idle_delete_sec without use; keep a copy of what must outlive it. " +
			"After idle_pause_sec without use it is paused, and the next call wakes it. Its network access is set by the API key's owner.",
		InputSchema: strictObj(map[string]any{
			"template":    str("Default: the server's"),
			"name":        str("For people"),
			"timeout_sec": map[string]any{"type": "integer", "description": "Delete it after this long (default: the key's limit, or never)"},
			"metadata":    metadataSchema("Labels, shown by list_sandboxes"),
			"queue_sec":   map[string]any{"type": "integer", "description": "Without a free place, wait this long for one"},
			"vcpus":       map[string]any{"type": "integer"},
			"memory_mib":  map[string]any{"type": "integer"},
			"disk_mib":    map[string]any{"type": "integer"},
		}),
		Annotations: map[string]bool{"destructiveHint": false},
	},
	{
		Name:        "list_sandboxes",
		Description: "List the sandboxes this API key may use. Look here before creating one.",
		InputSchema: strictObj(map[string]any{}),
		Annotations: map[string]bool{"readOnlyHint": true},
	},
	{
		Name:        "fork_sandbox",
		Description: "Copy a sandbox, files and state, to try something risky or several ways at once. Returns the copy.",
		InputSchema: strictObj(map[string]any{
			"sandbox_id": str(""),
			"metadata":   metadataSchema("Default: the original's"),
		}, "sandbox_id"),
		Annotations: map[string]bool{"destructiveHint": false},
	},
	{
		Name: "resize_sandbox",
		Description: "Change the size of a sandbox. Its programs go on, unless restart is true. " +
			"Start small, and before a heavy build or after out of memory make it larger with revert_after_sec: it gets its size back when that time is over and it needs no more.",
		InputSchema: strictObj(map[string]any{
			"sandbox_id":       str(""),
			"vcpus":            map[string]any{"type": "integer"},
			"memory_mib":       map[string]any{"type": "integer"},
			"disk_mib":         map[string]any{"type": "integer", "description": "For good"},
			"revert_after_sec": map[string]any{"type": "integer", "description": "60 to 86400, such as 900"},
			"restart":          map[string]any{"type": "boolean", "description": "For a size that it can't get while it runs. Ends its programs, keeps its files"},
		}, "sandbox_id"),
		Annotations: map[string]bool{"destructiveHint": false},
	},
	{
		Name:        "stop_sandbox",
		Description: "Delete a sandbox and all its files. Call it when the work is done.",
		InputSchema: strictObj(map[string]any{"sandbox_id": str("")}, "sandbox_id"),
		Annotations: map[string]bool{"destructiveHint": true},
	},
}

// mcpGlobalTools are the tools of /mcp: the above, and those of /mcp/{id} with
// the sandbox as an argument.
var mcpGlobalTools = func() []mcpTool {
	tools := slices.Clone(mcpLifecycleTools)
	for _, t := range mcpTools {
		props := maps.Clone(t.InputSchema["properties"].(map[string]any))
		props["sandbox_id"] = str("")
		required, _ := t.InputSchema["required"].([]string)
		t.InputSchema = strictObj(props, append([]string{"sandbox_id"}, required...)...)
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
			"and call stop_sandbox at the end. If a command runs out of memory, use resize_sandbox and run it once more. " + mcpHowTo,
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
		switch limitOf(err) {
		case store.LimitRequests, store.LimitSnapshots:
			return shown.Error()
		case store.LimitStartsMinute, store.LimitStartsHour, store.LimitStartsDay:
			return shown.Error() + "; stop_sandbox doesn't change that, but one from list_sandboxes can be used"
		}
		return shown.Error() + "; stop_sandbox one that is no longer needed, or use one from list_sandboxes"
	}
	if ae := (*apiError)(nil); errors.As(err, &ae) && ae.url != "" {
		return shown.Error() + " (" + ae.url + ")"
	}
	return s.hinted(r.Context(), callerOf(r).owner, shown.Error())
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
			Name       string            `json:"name"`
			Metadata   map[string]string `json:"metadata"`
			QueueSec   int               `json:"queue_sec"`
			VCPUs      *int              `json:"vcpus"`
			MemoryMiB  *int              `json:"memory_mib"`
			DiskMiB    *int              `json:"disk_mib"`
		}
		if err := strictArgs(raw, &a); err != nil {
			return "create_sandbox: " + err.Error() + ". It takes only template, name, timeout_sec, metadata, queue_sec, vcpus, memory_mib and disk_mib; everything else is set by the owner of the API key", true, nil
		}
		size, err := sizeBody{VCPUs: a.VCPUs, MemoryMiB: a.MemoryMiB, DiskMiB: a.DiskMiB}.request()
		if err != nil {
			return "", true, err
		}
		ctx, cancel := context.WithTimeout(r.Context(), createTimeout)
		defer cancel()
		sb, err := s.create(ctx, c, proto.CreateSandboxRequest{Template: a.Template, Name: a.Name, TimeoutSec: a.TimeoutSec, Metadata: a.Metadata, QueueSec: a.QueueSec,
			VCPUs: size.VCPUs, MemoryMiB: size.MemoryMiB, DiskMiB: size.DiskMiB})
		if err != nil {
			return "", true, err
		}
		return toolJSON(toMCP(c, sb)), false, nil
	case "list_sandboxes":
		if err := strictArgs(raw, &struct{}{}); err != nil {
			return "list_sandboxes: " + err.Error(), true, nil
		}
		list, err := s.listAll(r.Context(), c)
		if err != nil {
			return "", true, s.storeErr(err)
		}
		out := make([]mcpSandbox, 0, len(list))
		for _, sb := range list {
			out = append(out, toMCP(c, sb))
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
		return toolJSON(toMCP(c, child)), false, nil
	case "resize_sandbox":
		var a struct {
			SandboxID string `json:"sandbox_id"`
			sizeBody
		}
		if err := strictArgs(raw, &a); err != nil {
			return "resize_sandbox: " + err.Error(), true, nil
		}
		req, err := a.request()
		if err != nil {
			return "", true, err
		}
		if a.SandboxID == "" {
			return "sandbox_id is required", true, nil
		}
		if req == (proto.ResizeRequest{}) {
			return "nothing to change: give at least one of vcpus, memory_mib, disk_mib, revert_after_sec, restart", true, nil
		}
		ctx, cancel := context.WithTimeout(r.Context(), createTimeout)
		defer cancel()
		return s.resizeTool(ctx, c, a.SandboxID, req)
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

// mcpSize is the answer of resize_sandbox.
type mcpSize struct {
	SandboxID  string            `json:"sandbox_id"`
	Size       *proto.Size       `json:"size,omitempty"`
	NextSize   *proto.Size       `json:"next_size,omitempty"`
	SizeRevert *proto.SizeRevert `json:"size_revert,omitempty"`
	Note       string            `json:"note,omitempty"`
}

// resizeTool resizes a sandbox and says what size it has then: after a restart,
// once that is over.
func (s *Server) resizeTool(ctx context.Context, c caller, id string, req proto.ResizeRequest) (text string, failed bool, err error) {
	sb, nc, err := s.findSandbox(ctx, c, id)
	if err != nil {
		return "", true, err
	}
	ns, err := s.resize(ctx, c, &sb, nc, req)
	if err != nil {
		return "", true, err
	}
	out := mcpSize{SandboxID: sb.ID}
	for req.Restart && ns.Rebuild != nil && ns.Rebuild.State == proto.RebuildRunning {
		select {
		case <-ctx.Done():
		case <-time.After(resizePoll):
			ns = proto.NodeSandbox{}
			if err = nc.do(ctx, http.MethodGet, "/internal/v1/sandboxes/"+sb.ID, nil, &ns); err == nil {
				continue
			}
			if ctx.Err() == nil {
				return "", true, err
			}
		}
		out.Note = "It still restarts: other tools fail on it until that is over."
		return toolJSON(out), false, nil
	}
	s.noteSize(ctx, &sb, ns.Size)
	out.Size, out.NextSize, out.SizeRevert = ns.Size, ns.NextSize, ns.SizeRevert
	switch b := ns.Rebuild; {
	case req.Restart && b != nil && b.State == proto.RebuildFailed:
		out.Note = "The restart failed while " + b.Step + ": " + cleanReason(b.Error) + ". The sandbox has its old size and all of its files."
		return toolJSON(out), true, nil
	case ns.NextSize != nil:
		out.Note = "next_size waits for a restart: this sandbox can't get it while it runs. Calling this again with restart=true does it now, and ends its programs."
	case ns.SizeRevert != nil:
		out.Note = "It gets size_revert back after that time, once it needs no more. Calling this again with revert_after_sec alone moves the time."
	}
	return toolJSON(out), false, nil
}

// resizePoll is how often resizeTool asks whether a restart is over.
const resizePoll = 300 * time.Millisecond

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
	Name      string            `json:"name,omitempty"`
	State     string            `json:"state"`
	Template  string            `json:"template"`
	ParentID  string            `json:"parent_id,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	ExpiresAt *time.Time        `json:"expires_at,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	proto.IdleLimits
	// Queue and Note are for one that waits to be started.
	Queue *proto.SandboxQueue `json:"queue,omitempty"`
	Note  string              `json:"note,omitempty"`
}

func toMCP(c caller, sb store.Sandbox) mcpSandbox {
	note := ""
	if sb.Queue != nil {
		note = "This sandbox waits for a free place and has not started: other tools fail on it until list_sandboxes shows it as running. It starts by itself, or is deleted at queue.expires_at. stop_sandbox takes it out of the queue; stopping another sandbox makes room."
	}
	return mcpSandbox{
		Queue: queueOf(sb), Note: note,
		SandboxID: sb.ID, Name: sb.Name, State: sb.State, Template: sb.TemplateID, ParentID: sb.ParentID,
		CreatedAt: sb.CreatedAt, ExpiresAt: sb.ExpiresAt, Metadata: sb.Metadata, IdleLimits: idleNow(c.limits(), sb),
	}
}

func toolJSON(v any) string {
	b, _ := json.Marshal(v) // only strings, numbers and times
	return string(b)
}

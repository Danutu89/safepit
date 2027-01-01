package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/store"
)

// The tools that act on one sandbox, and /mcp/{id}, which offers only them.
// mcp_global.go has /mcp, mcp_protocol.go the protocol.

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// Annotations are hints for the client: whether to ask its user first.
	Annotations map[string]bool `json:"annotations,omitempty"`
}

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// An argument whose name says it all has no description: each is in the context
// of every request that a model makes.
func arg(kind, desc string) map[string]any {
	a := map[string]any{"type": kind}
	if desc != "" {
		a["description"] = desc
	}
	return a
}

func str(desc string) map[string]any     { return arg("string", desc) }
func integer(desc string) map[string]any { return arg("integer", desc) }
func yesNo(desc string) map[string]any   { return arg("boolean", desc) }

func choice(desc string, of ...string) map[string]any {
	a := str(desc)
	a["enum"] = of
	return a
}

var mcpTools = append([]mcpTool{
	{
		Name: "exec",
		Description: "Run a shell command, as root by default. Its cwd and variables are gone at the next call. " +
			"Long output loses its middle. A command still running after wait_ms goes on as a job.",
		InputSchema: strictObj(map[string]any{
			"command":    str("For /bin/sh -c"),
			"cwd":        str("Default: the workdir"),
			"user":       str(""),
			"timeout_ms": integer("Kill it after this long"),
			"wait_ms":    integer("Wait this long for its end (default 45000, at most 50000)"),
			"background": yesNo("Start it as a job and return at once, as for a server"),
		}, "command"),
	},
	jobTool,
	{
		Name:        "read_file",
		Description: "Read a text file, or some of its lines.",
		InputSchema: strictObj(map[string]any{
			"path":   str("Absolute, or from the workdir"),
			"offset": integer("First line (default 1)"),
			"limit":  integer("Lines (default 2000)"),
		}, "path"),
		Annotations: map[string]bool{"readOnlyHint": true},
	},
	{
		Name:        "write_file",
		Description: "Make a file, with its directories, or replace all of it.",
		InputSchema: strictObj(map[string]any{"path": str(""), "content": str("")}, "path", "content"),
	},
	editFileTool,
	{
		Name:        "list_files",
		Description: "List a directory: d or f, size, path.",
		InputSchema: strictObj(map[string]any{"path": str("Default: the workdir")}),
		Annotations: map[string]bool{"readOnlyHint": true},
	},
	{
		Name:        "get_preview_url",
		Description: "Public URL of an HTTP server on a port of the sandbox.",
		InputSchema: strictObj(map[string]any{"port": integer("")}, "port"),
		Annotations: map[string]bool{"readOnlyHint": true},
	},
}, slices.Concat(desktopTools, accessTools)...)

// mcpHowTo is in the instructions of both URLs.
const mcpHowTo = "Files and jobs stay between calls. An answer has at most 10,000 bytes of text: search with exec (grep, sed -n) rather than reading everything. " +
	"The network may be limited and no tool changes that: when exec says that Safepit blocked a host, ask a human with request_access."

// handleMCP serves /mcp/{id}: the tools of one sandbox.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	sb, nc, err := s.loadSandbox(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.serveMCP(w, r, mcpEndpoint{
		instructions: "Tools act on sandbox " + sb.ID + ", a Linux computer. " + mcpHowTo,
		tools:        mcpTools,
		call: func(r *http.Request, name string, args json.RawMessage) ([]mcpContent, bool) {
			return s.toolOf(r, sb, nc, name, args)
		},
		// Only a sandbox the node paused by itself: a client that lists its
		// tools when it starts must not bring one back from disk.
		opened: func() { s.wakeAhead(nil, sb, nc, false) },
	})
}

// answerCut is said of a sandbox whose answer started and broke off, while its
// node still answers: the sandbox was deleted, forked on gVisor, or lost.
const answerCut = "lost the connection to the sandbox before the whole answer arrived"

// guestErr is what a tool says about a failed guest call: the guest's own
// words, that its answer was cut, or only that the node did not answer.
func guestErr(ctx context.Context, nc *nodeConn, err error) string {
	var se *guest.StatusError
	if errors.As(err, &se) {
		if se.Code == http.StatusUnauthorized { // the node's, never the guest's
			return nc.unreachable(errNodeRefused).Error()
		}
		return toolWords(se)
	}
	var cut *guest.CutAnswerError
	if errors.As(err, &cut) && nc.answers(ctx) {
		nc.logger().InfoContext(ctx, "answer from a sandbox was cut", "node", nc.id, "err", cut.Err)
		return answerCut
	}
	return nc.unreachable(err).Error()
}

// sandboxTool runs one of mcpTools in sb, except for desktopTools. It returns the tool's text and whether
// it failed; wrong arguments are a failure too, which the model can correct.
func (s *Server) sandboxTool(r *http.Request, sb store.Sandbox, nc *nodeConn, name string, raw json.RawMessage) (string, bool) {
	ctx := r.Context()
	gc := s.guestClient(ctx, nc, sb.ID)
	var a toolArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
	}
	switch name {
	case "exec":
		return s.execTool(ctx, sb, nc, gc, a)
	case "job":
		return s.jobTool(ctx, nc, gc, a)
	case "read_file":
		return s.readFileTool(ctx, nc, gc, a)
	case "edit_file":
		return s.editFileTool(ctx, nc, gc, a)
	case "write_file":
		if err := gc.WriteFile(ctx, a.Path, []byte(a.Content)); err != nil {
			return fileErr(ctx, nc, a.Path, err), true
		}
		return fmt.Sprintf("wrote %d bytes to %s", len(a.Content), a.Path), false
	case "list_files":
		return s.listFilesTool(ctx, nc, gc, a.Path)
	case "get_preview_url":
		if a.Port <= 0 || a.Port > 65535 {
			return "port must be 1-65535", true
		}
		if err := checkPreviewPort(a.Port); err != nil {
			return err.Error(), true
		}
		return s.previewURLFor(r, sb, a.Port), false
	}
	return "unknown tool: " + name, true
}

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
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

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

var mcpTools = append([]mcpTool{
	{
		Name:        "exec",
		Description: "Run a shell command in the sandbox and return its exit code, stdout and stderr. Set background=true for long-running processes (dev servers); it returns the PID.",
		InputSchema: obj(map[string]any{
			"command":    str("Shell command, run with /bin/sh -c"),
			"cwd":        str("Working directory (default: the sandbox workdir)"),
			"user":       str("Name of the user to run as (default: root)"),
			"timeout_ms": map[string]any{"type": "integer", "description": "Kill after this many milliseconds (foreground only)"},
			"background": map[string]any{"type": "boolean", "description": "Start detached and return immediately"},
		}, "command"),
	},
	{
		Name:        "read_file",
		Description: "Read a text file from the sandbox.",
		InputSchema: obj(map[string]any{"path": str("File path")}, "path"),
		Annotations: map[string]bool{"readOnlyHint": true},
	},
	{
		Name:        "write_file",
		Description: "Create or overwrite a file in the sandbox (parent directories are created).",
		InputSchema: obj(map[string]any{"path": str("File path"), "content": str("Full file content")}, "path", "content"),
	},
	{
		Name:        "list_files",
		Description: "List a directory in the sandbox.",
		InputSchema: obj(map[string]any{"path": str("Directory (default: workdir)")}),
		Annotations: map[string]bool{"readOnlyHint": true},
	},
	{
		Name:        "get_preview_url",
		Description: "Public URL for an HTTP server listening on a port inside the sandbox.",
		InputSchema: obj(map[string]any{"port": map[string]any{"type": "integer", "description": "Port inside the sandbox"}}, "port"),
		Annotations: map[string]bool{"readOnlyHint": true},
	},
}, slices.Concat(desktopTools, accessTools)...)

// handleMCP serves /mcp/{id}: the tools of one sandbox.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	sb, nc, err := s.loadSandbox(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.serveMCP(w, r, mcpEndpoint{
		instructions: "Tools act on sandbox " + sb.ID + ". Files and processes persist between calls.",
		tools:        mcpTools,
		call: func(r *http.Request, name string, args json.RawMessage) ([]mcpContent, bool) {
			return s.toolOf(r, sb, nc, name, args)
		},
		// Only a sandbox the node paused by itself: a client that lists its
		// tools when it starts must not bring one back from disk.
		opened: func() { s.wakeAhead(sb, nc, false) },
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
		return se.Error()
	}
	var cut *guest.CutAnswerError
	if errors.As(err, &cut) && nc.answers(ctx) {
		nc.logger().Info("answer from a sandbox was cut", "node", nc.id, "err", cut.Err)
		return answerCut
	}
	return nc.unreachable(err).Error()
}

// sandboxTool runs one of mcpTools in sb, except for desktopTools. It returns the tool's text and whether
// it failed; wrong arguments are a failure too, which the model can correct.
func (s *Server) sandboxTool(r *http.Request, sb store.Sandbox, nc *nodeConn, name string, raw json.RawMessage) (string, bool) {
	ctx := r.Context()
	gc := s.guestClient(nc, sb.ID)
	var a struct {
		Command    string `json:"command"`
		Cwd        string `json:"cwd"`
		User       string `json:"user"`
		TimeoutMs  int    `json:"timeout_ms"`
		Background bool   `json:"background"`
		Path       string `json:"path"`
		Content    string `json:"content"`
		Port       int    `json:"port"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
	}
	switch name {
	case "exec":
		if a.Command == "" {
			return "command is required", true
		}
		defer s.usage(ctx, sb, "exec")
		res, err := gc.Exec(ctx, proto.ExecRequest{Shell: a.Command, Cwd: a.Cwd, User: a.User, TimeoutMs: a.TimeoutMs, Background: a.Background})
		if err != nil {
			msg := guestErr(ctx, nc, err)
			if msg == answerCut {
				msg += "; the command may have run, in part or in full"
			}
			return msg, true
		}
		if a.Background {
			if res.Error != "" {
				return "could not start: " + res.Error, true
			}
			return fmt.Sprintf("started in background, pid %d", res.PID), false
		}
		var b strings.Builder
		fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
		if res.OOMKilled {
			b.WriteString("killed: the sandbox ran out of memory; use less, or a sandbox with more memory\n")
		} else if res.TimedOut {
			b.WriteString("timed out\n")
		} else if res.Error != "" {
			b.WriteString("error: " + res.Error + "\n")
		}
		if res.Truncated {
			b.WriteString("output truncated: only the beginning is below; write it to a file to read the rest\n")
		}
		if res.Stdout != "" {
			b.WriteString("--- stdout ---\n" + res.Stdout)
			if !strings.HasSuffix(res.Stdout, "\n") {
				b.WriteString("\n")
			}
		}
		if res.Stderr != "" {
			b.WriteString("--- stderr ---\n" + res.Stderr)
		}
		return b.String(), res.ExitCode != 0
	case "read_file":
		data, err := gc.ReadFile(ctx, a.Path)
		if err != nil {
			return guestErr(ctx, nc, err), true
		}
		return string(data), false
	case "write_file":
		if err := gc.WriteFile(ctx, a.Path, []byte(a.Content)); err != nil {
			return guestErr(ctx, nc, err), true
		}
		return fmt.Sprintf("wrote %d bytes to %s", len(a.Content), a.Path), false
	case "list_files":
		p := a.Path
		if p == "" {
			p = "."
		}
		list, err := gc.ListFiles(ctx, p)
		if err != nil {
			return guestErr(ctx, nc, err), true
		}
		var b strings.Builder
		for _, e := range list {
			kind := "f"
			if e.IsDir {
				kind = "d"
			}
			fmt.Fprintf(&b, "%s %10d %s\n", kind, e.Size, e.Path)
		}
		return b.String(), false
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

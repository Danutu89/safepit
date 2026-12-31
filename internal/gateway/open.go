package gateway

import (
	"context"
	"net/http"
	"strings"

	"github.com/Danutu89/safepit/internal/openset"
	"github.com/Danutu89/safepit/internal/proto"
)

// Open is what clients and other replicas have open on this gateway, by kind
// (openset), connections that were hijacked included. The calls of nodes and
// their tunnels don't count: a node dials again.
func (s *Server) Open() map[string]int { return s.open.Open() }

// WaitClosed returns once nothing of Open is left, or the error of ctx. The
// last answer may still be on its way out: http.Server.Shutdown waits for that.
func (s *Server) WaitClosed(ctx context.Context) error { return s.open.WaitClosed(ctx) }

// WaitCommands is WaitClosed for the requests that do something, which are those
// that a stop without --ha waits for (admit).
func (s *Server) WaitCommands(ctx context.Context) error { return s.open.WaitCommands(ctx) }

// opened counts a request of a client until done.
func (s *Server) opened(r *http.Request, preview bool, port int) (done func()) {
	if !preview && strings.HasPrefix(r.URL.Path, "/internal/") {
		return func() {} // of a node
	}
	return s.open.Begin(requestKind(r, preview, port), !preview && r.Method != http.MethodGet && r.Method != http.MethodHead)
}

func requestKind(r *http.Request, preview bool, port int) string {
	if preview {
		if port == proto.DesktopPort && strings.HasPrefix(r.URL.EscapedPath(), streamPath) {
			return openset.Desktop
		}
		return openset.Preview
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/sandboxes/")
	if !ok {
		return openset.Other
	}
	_, what, _ := strings.Cut(rest, "/")
	switch what, _, _ = strings.Cut(what, "/"); what {
	case "exec":
		return openset.Exec
	case "pty":
		return openset.Terminal
	case "tunnel":
		return openset.Tunnel
	}
	return openset.Other
}

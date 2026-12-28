package gateway

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// What the tools say when something fails: in their own words, not those of
// REST, and with what to do about it.

const sandboxNotFound = "sandbox not found"

// toolWords is what a tool says about a call that the guest, or its node,
// refused.
func toolWords(se *guest.StatusError) string {
	switch {
	case se.Kind == proto.CodeSandboxPaused:
		return "the sandbox was paused by its owner, and stays paused until they resume it; no tool can do that"
	case se.Message == "":
		return "the sandbox refused the call: " + strings.ToLower(http.StatusText(se.Code))
	}
	return strings.Replace(se.Message, "is a directory; use /v1/files/list", "is a directory; use list_files", 1)
}

// fileErr is guestErr for a call about the file or directory at path.
func fileErr(ctx context.Context, nc *nodeConn, path string, err error) string {
	msg := guestErr(ctx, nc, err)
	var se *guest.StatusError
	if !errors.As(err, &se) {
		return msg
	}
	switch {
	case se.Code == http.StatusRequestEntityTooLarge:
		return path + " is too large; use exec, for example with head, sed -n or grep"
	case strings.HasPrefix(msg, "is a directory"), strings.HasPrefix(msg, "not a regular file"):
		return path + ": " + msg
	case strings.HasSuffix(msg, "no such file or directory"):
		return msg + "; list_files shows what is there"
	}
	return msg
}

// hinted adds to an error of a sandbox, or of making one, what the agent can do
// about it.
func (s *Server) hinted(ctx context.Context, msg string) string {
	switch {
	case msg == sandboxNotFound:
		return msg + "; list_sandboxes shows those there are"
	case strings.HasPrefix(msg, "unknown template "):
		if names := s.templateNames(ctx); names != "" {
			return msg + "; there are: " + names
		}
	}
	return msg
}

// templateNames are those that create_sandbox takes, or "" if they aren't known.
func (s *Server) templateNames(ctx context.Context) string {
	list, err := s.cfg.Store.ListTemplates(ctx)
	if err != nil {
		return ""
	}
	slices.SortFunc(list, func(a, b store.Template) int { return cmp.Compare(a.ID, b.ID) })
	var names []string
	for _, t := range list {
		name := oneLine(t.ID)
		if t.ID == s.cfg.DefaultTemplate {
			name += " (default)"
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// What an agent learns of the egress policy: which hosts it blocked while a
// command ran, and the state of the access it asked for. Never the policy
// itself, nor a way to change it: a human approves.

var accessTools = []mcpTool{{
	Name: "request_access",
	Description: "Ask a human to let this sandbox reach more hosts, after Safepit's egress policy blocked them (exec says \"Safepit blocked: ...\"). " +
		"It changes nothing by itself: it returns the request and its state. Ask your user to run `sp access approve <id>`, " +
		"then call request_access again with the same hosts to see whether it was approved, denied or is still pending.",
	InputSchema: strictObj(map[string]any{
		"hosts":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Host names, as exec reported them (e.g. pypi.org)"},
		"reason": str("Why the task needs them, in one sentence, for the human who decides"),
	}, "hosts"),
	Annotations: map[string]bool{"destructiveHint": false},
}}

// requestAccessTool runs request_access for sb: it reports the state of the
// latest request for the same hosts, or makes one. A denied one is reported,
// not asked again: the agent would only ask until someone says yes.
func (s *Server) requestAccessTool(r *http.Request, sb store.Sandbox, raw json.RawMessage) (string, bool) {
	var a struct {
		SandboxID string   `json:"sandbox_id"` // that of /mcp, already found
		Hosts     []string `json:"hosts"`
		Reason    string   `json:"reason"`
	}
	if err := strictArgs(raw, &a); err != nil {
		return "request_access: " + err.Error() + ". It takes hosts and reason", true
	}
	ctx, c := r.Context(), callerOf(r)
	hosts, err := accessHosts(a.Hosts)
	if err != nil {
		return s.toolErr(r, err), true
	}
	if p := s.sealedPolicy(sb); p != nil {
		missing := slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return egress.Covered(p.AllowDomains, h) })
		if len(missing) == 0 {
			return "Allowed: this sandbox may reach " + strings.Join(hosts, ", ") + ". Retry the command. " +
				"If Safepit still refuses it, the reason is another one (a private address, for one); ask your user.", false
		}
		hosts = missing
	}
	list, err := s.cfg.Store.ListAccessRequests(ctx, store.AccessRequestQuery{OwnerID: c.owner, SandboxID: sb.ID})
	if err != nil {
		return s.toolErr(r, s.storeErr(err)), true
	}
	for _, ar := range slices.Backward(list) {
		if !slices.Equal(ar.Hosts, hosts) {
			continue
		}
		if ar.State == proto.AccessDenied {
			return toolJSON(accessInfo(ar)) + "\nDenied by a human. Don't ask again: do the task without these hosts, or ask your user.", false
		}
		if ar.State == proto.AccessPending {
			return accessPendingText(ar), false
		}
		break // approved, and taken away since: ask again
	}
	ar, _, err := s.askAccess(ctx, c, sb, proto.CreateAccessRequest{Hosts: hosts, Reason: a.Reason})
	if err != nil {
		return s.toolErr(r, err), true
	}
	return accessPendingText(ar), false
}

func accessPendingText(ar store.AccessRequest) string {
	return toolJSON(accessInfo(ar)) + "\nPending: nothing changes until a human approves it. Ask your user to run: sp access approve " + ar.ID +
		"\nThen call request_access again with the same hosts to see its state."
}

const (
	// blockedLookup bounds the call that finds what was blocked during an exec:
	// the exec has its answer by then, and must not wait for this.
	blockedLookup = 500 * time.Millisecond
	// blockedSlack widens the window of an exec, for the time its answer took.
	blockedSlack = 250 * time.Millisecond
	// blockedShown is how many hosts the note names.
	blockedShown = 5
)

// withBlockedNote adds to the answer of a foreground exec that ran for took the
// hosts that Safepit refused meanwhile. Commands that run at once in a
// sandbox can't be told apart, and the note says so. When they can't be
// found, the answer stays as it is.
func (s *Server) withBlockedNote(ctx context.Context, sb store.Sandbox, nc *nodeConn, raw json.RawMessage, text string, took time.Duration) string {
	var a struct {
		Background bool `json:"background"`
	}
	if json.Unmarshal(raw, &a) == nil && a.Background {
		return text
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), blockedLookup)
	defer cancel()
	var list []proto.BlockedHost
	within := (took + blockedSlack).Milliseconds()
	if err := s.blockedOn(ctx, sb, nc, "?within_ms="+strconv.FormatInt(within, 10), &list); err != nil || len(list) == 0 {
		return text
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + blockedNote(list)
}

// blockedNote is the line about list for a model. The hosts are the proxy's
// canonical names: no character in them needs escaping.
func blockedNote(list []proto.BlockedHost) string {
	names := make([]string, 0, blockedShown)
	for _, h := range list[:min(len(list), blockedShown)] {
		if h.Port > 0 {
			names = append(names, h.Host+":"+strconv.Itoa(h.Port))
		} else {
			names = append(names, h.Host)
		}
	}
	more := ""
	if len(list) > blockedShown {
		more = fmt.Sprintf(" and %d more", len(list)-blockedShown)
	}
	return "Safepit blocked: " + strings.Join(names, ", ") + more +
		" (not allowed for this sandbox; refused while this command ran, by it or by another process of the sandbox). Ask with request_access.\n"
}

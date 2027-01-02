package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// What a key was used for lately, for a page that shows whether an agent that
// was just set up works: sp logged in, the agent connected, and each tool that it
// called. Never the arguments of a tool or its answer.

const (
	// activityKept is how long it is kept.
	activityKept = 24 * time.Hour
	// maxActivityWaiting is how much may wait for a store that doesn't answer;
	// the rest is not recorded.
	maxActivityWaiting = 1000
	activityPage       = 50
	maxActivityPage    = 200
)

// activityWriter writes beside the requests, which don't wait for it. What comes
// while it writes goes together in the next write.
type activityWriter struct {
	mu      sync.Mutex
	waiting []store.KeyActivity
	writing bool
}

// isLogin reports whether r is the request with which sp login tries a key.
func isLogin(r *http.Request) bool {
	c := callerOf(r).client
	return c != nil && c.Kind == proto.ClientCLI && strings.HasSuffix(r.UserAgent(), proto.LoginMark)
}

// active records what the key of r was just used for. As with events, only an
// admin token can read it, so without one nothing is stored.
func (s *Server) active(r *http.Request, a proto.KeyActivity) {
	c := callerOf(r)
	if c.admin != "" || !s.eventsOn(r.Context()) {
		return
	}
	row := store.KeyActivity{ID: newID("act_"), KeyID: cmp.Or(c.keyID, c.tokenID), Type: a.Type, Tool: a.Tool,
		SandboxID: a.SandboxID, OK: a.OK, At: time.Now().UTC().Truncate(time.Microsecond)}
	if c.sandboxID != "" {
		row.TokenID = c.tokenID
	}
	if c.client != nil {
		j, _ := json.Marshal(c.client) // it is all strings
		row.Client = string(j)
	}
	w := &s.activity
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.waiting) >= maxActivityWaiting {
		return
	}
	w.waiting = append(w.waiting, row)
	if !w.writing {
		w.writing = true
		go s.writeActivity()
	}
}

// writeActivity writes what waits, until nothing does.
func (s *Server) writeActivity() {
	w := &s.activity
	for {
		w.mu.Lock()
		rows := w.waiting
		w.waiting, w.writing = nil, len(rows) > 0
		w.mu.Unlock()
		if len(rows) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(s.baseCtx, discardTimeout)
		err := s.cfg.Store.AddKeyActivity(ctx, rows)
		cancel()
		if err != nil && s.baseCtx.Err() == nil {
			s.log.Warn("what API keys were used for is not recorded", "uses", len(rows), "err", err)
		}
	}
}

// calledSandbox is the sandbox that a tool call was about: that of the URL, the
// one it named, or the one it made.
func calledSandbox(r *http.Request, args json.RawMessage, content []mcpContent, failed bool) string {
	var a struct {
		SandboxID string `json:"sandbox_id"`
	}
	if a.SandboxID = r.PathValue("id"); a.SandboxID != "" {
		return a.SandboxID
	}
	if json.Unmarshal(args, &a); a.SandboxID == "" && !failed && len(content) == 1 {
		json.Unmarshal([]byte(content[0].Text), &a)
	}
	return clientText(a.SandboxID)
}

func (s *Server) handleAdminKeyActivity(w http.ResponseWriter, r *http.Request, owner string) {
	k, err := s.ownerKey(r, owner)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	q, limit, since := r.URL.Query(), activityPage, time.Now().Add(-activityKept)
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > maxActivityPage {
			s.writeErr(w, r, badBody("limit must be from 1 to %d", maxActivityPage))
			return
		}
	}
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			s.writeErr(w, r, badBody("since must be a time like 2027-01-10T09:00:00Z"))
			return
		}
		if t.After(since) {
			since = t
		}
	}
	key, token := k.ID, ""
	if k.SandboxID != "" {
		token = k.ID
		if k.ParentID != "" && !isAdminID(k.ParentID) {
			key = k.ParentID
		}
	}
	rows, err := s.cfg.Store.ListKeyActivity(r.Context(), key, token, since, limit)
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	out := make([]proto.KeyActivity, len(rows))
	for i, a := range rows {
		out[i] = proto.KeyActivity{ID: a.ID, Type: a.Type, At: a.At.UTC(), OK: a.OK, Tool: a.Tool, SandboxID: a.SandboxID, TokenID: a.TokenID,
			Client: StoredClient(store.APIKey{LastClient: a.Client})}
	}
	writeJSON(w, http.StatusOK, out)
}

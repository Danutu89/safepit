package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The logs of a sandbox are on its node, which copies what services print out of
// it. Asking for them wakes nothing and isn't activity.

// handleLogs is GET /v1/sandboxes/{id}/logs.
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	page, err := s.logs(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) logs(r *http.Request) (*proto.LogPage, error) {
	in, q := r.URL.Query(), url.Values{}
	if in.Has("after") {
		n, err := strconv.ParseUint(in.Get("after"), 10, 63)
		if err != nil {
			return nil, badBody("after must be the cursor of an earlier answer, or 0 for the oldest entries")
		}
		q.Set("after", strconv.FormatUint(n, 10))
	}
	if in.Has("limit") {
		n, err := strconv.Atoi(in.Get("limit"))
		if err != nil || n < 1 || n > proto.MaxLogEntries {
			return nil, badBody("limit must be from 1 to %d", proto.MaxLogEntries)
		}
		q.Set("limit", strconv.Itoa(n))
	}
	sb, err := s.sandboxWithLogs(r.Context(), callerOf(r), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	nc, err := s.resolveNode(r.Context(), sb.NodeID)
	if err != nil {
		return nil, err
	}
	page := &proto.LogPage{}
	err = olderNode(nc.do(r.Context(), http.MethodGet, "/internal/v1/sandboxes/"+sb.ID+"/logs?"+q.Encode(), nil, page), nc, "keep logs")
	var ae *apiError
	if errors.As(err, &ae) && ae.code == http.StatusNotFound {
		return nil, &apiError{code: http.StatusNotFound, msg: "the sandbox is gone, and so are its logs"}
	}
	if err != nil {
		return nil, err
	}
	return page, nil
}

// sandboxWithLogs is ownSandbox that also finds one that is lost or deleted.
func (s *Server) sandboxWithLogs(ctx context.Context, c caller, id string) (store.Sandbox, error) {
	sb, err := s.ownSandbox(ctx, c, id)
	var ae *apiError
	ds, ok := s.cfg.Store.(store.DeletedStore)
	if !ok || !errors.As(err, &ae) || ae.code != http.StatusNotFound || !storableText(id) {
		return sb, err
	}
	gone, gerr := ds.GetDeletedSandbox(ctx, id)
	switch {
	case errors.Is(gerr, store.ErrNotFound):
		return sb, err
	case gerr != nil:
		return sb, s.storeErr(gerr)
	case !c.mayUse(gone):
		return sb, err
	}
	return gone, nil
}

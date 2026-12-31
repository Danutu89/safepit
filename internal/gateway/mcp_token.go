package gateway

import (
	"context"
	"net/http"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A token for the MCP endpoint of one sandbox, to hand to an agent that must
// reach nothing else. It is a row of api_keys bound to the sandbox: it goes
// away with the sandbox, and stops with the key that made it.

// actsFor returns the key k stands for: k itself, or for a bound token the key
// it was made with. ErrNotFound when that one no longer opens anything.
func (s *Server) actsFor(ctx context.Context, k store.APIKey) (store.APIKey, error) {
	if k.SandboxID == "" {
		return k, nil
	}
	if isAdminID(k.ParentID) {
		if err := s.linkWorks(ctx, k.ParentID); err != nil {
			return store.APIKey{}, err
		}
		return store.APIKey{OwnerID: k.OwnerID, Hash: k.Hash}, nil
	}
	parent, err := s.cfg.Store.GetAPIKey(ctx, k.ParentID)
	if err == nil && (parent.RevokedAt != nil || parent.SandboxID != "" || parent.OwnerID != k.OwnerID) {
		err = store.ErrNotFound
	}
	if err != nil {
		return store.APIKey{}, err
	}
	return parent, nil
}

// linkWorks returns ErrNotFound when the key or the token of the admin API that
// a link was made with (caller.linkID) no longer opens anything.
func (s *Server) linkWorks(ctx context.Context, id string) error {
	if isAdminID(id) {
		t, err := s.cfg.Store.GetAdminToken(ctx, id)
		if err == nil && t.RevokedAt != nil {
			err = store.ErrNotFound
		}
		return err
	}
	k, err := s.cfg.Store.GetAPIKey(ctx, id)
	if err == nil && k.RevokedAt != nil {
		err = store.ErrNotFound
	}
	if err == nil {
		_, err = s.actsFor(ctx, k)
	}
	return err
}

func (s *Server) handleMCPToken(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	sb, err := s.ownSandbox(r.Context(), c, r.PathValue("id"))
	if err == nil && sb.State == proto.StateLost {
		err = lostError(sb)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	token, shown := NewAPIKey(s.cfg.Region)
	k := store.APIKey{
		ID:        newID("key"),
		OwnerID:   c.owner,
		Name:      "mcp " + sb.ID,
		Hash:      store.HashKey(token),
		Prefix:    shown,
		SandboxID: sb.ID,
		ParentID:  c.linkID(),
	}
	if err := s.cfg.Store.CreateAPIKey(r.Context(), k); err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, proto.MCPToken{ID: k.ID, Token: token, SandboxID: sb.ID})
}

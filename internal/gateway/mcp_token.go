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
	parent, err := s.cfg.Store.GetAPIKey(ctx, k.ParentID)
	if err == nil && (parent.RevokedAt != nil || parent.SandboxID != "" || parent.OwnerID != k.OwnerID) {
		err = store.ErrNotFound
	}
	if err != nil {
		return store.APIKey{}, err
	}
	return parent, nil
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
	token := randomToken("sp_")
	k := store.APIKey{
		ID:        newID("key"),
		OwnerID:   c.owner,
		Name:      "mcp " + sb.ID,
		Hash:      store.HashKey(token),
		Prefix:    token[:12],
		SandboxID: sb.ID,
		ParentID:  c.keyID,
	}
	if err := s.cfg.Store.CreateAPIKey(r.Context(), k); err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, proto.MCPToken{ID: k.ID, Token: token, SandboxID: sb.ID})
}

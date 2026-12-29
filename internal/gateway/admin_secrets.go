package gateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The secrets of an owner in the admin API. Values only come in: no answer,
// error or log has one.

func (s *Server) adminSecret(sec store.Secret) proto.AdminSecret {
	out := proto.AdminSecret{OwnerID: sec.OwnerID, Name: sec.Name, Bindings: []proto.SecretBinding{}, Env: []string{},
		Version: sec.Version, CreatedAt: sec.CreatedAt.UTC(), UpdatedAt: sec.UpdatedAt.UTC()}
	cfg, _, err := openSecret(s.secretKey, sec)
	if err != nil { // what its row says of it can't be trusted
		s.log.Error("a secret can't be read; was the cluster secret changed?", "owner", sec.OwnerID, "secret", sec.Name, "err", err)
		out.Unreadable = true
		return out
	}
	for _, b := range cfg.Bindings {
		out.Bindings = append(out.Bindings, proto.SecretBinding{Domain: b.Domain, Header: b.Header, Format: b.Format, OnlySent: b.OnlySent})
	}
	out.Env, out.Placeholder = append(out.Env, cfg.Env...), cfg.Placeholder
	return out
}

// oneSecret is adminSecret with the rollout.
func (s *Server) oneSecret(ctx context.Context, sec store.Secret) (proto.AdminSecret, error) {
	out := s.adminSecret(sec)
	var err error
	out.Rollout, err = s.rollout(ctx, sec)
	return out, err
}

func (s *Server) handleAdminSecrets(w http.ResponseWriter, r *http.Request, owner string) {
	all, err := s.cfg.Store.ListSecrets(r.Context(), owner)
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	out := make([]proto.AdminSecret, len(all))
	for i, sec := range all {
		out[i] = s.adminSecret(sec)
	}
	writeJSON(w, http.StatusOK, out)
}

// ownerSecret is the secret of the path; false when the owner has none.
func (s *Server) ownerSecret(r *http.Request, owner string) (store.Secret, bool, error) {
	all, err := s.cfg.Store.ListSecrets(r.Context(), owner)
	if err != nil {
		return store.Secret{}, false, s.storeErr(err)
	}
	i := slices.IndexFunc(all, func(sec store.Secret) bool { return sec.Name == r.PathValue("secret") })
	if i < 0 {
		return store.Secret{}, false, nil
	}
	return all[i], true, nil
}

var errNoSecret = &apiError{code: http.StatusNotFound, msg: "this owner has no such secret"}

func (s *Server) handleAdminSecret(w http.ResponseWriter, r *http.Request, owner string) {
	sec, ok, err := s.ownerSecret(r, owner)
	if err == nil && !ok {
		err = errNoSecret
	}
	var out proto.AdminSecret
	if err == nil {
		out, err = s.oneSecret(r.Context(), sec)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// secretConfig is what a request says of a secret, apart from its value.
func secretConfig(req proto.PutSecretRequest) (SecretConfig, error) {
	if req.Provider == "" {
		cfg := SecretConfig{Env: req.Env, Placeholder: req.Placeholder}
		for _, b := range req.Bindings {
			cfg.Bindings = append(cfg.Bindings, Binding{Domain: b.Domain, Header: b.Header, Format: b.Format, OnlySent: b.OnlySent})
		}
		return cfg, nil
	}
	cfg, ok := SecretProviders[req.Provider]
	if !ok {
		return cfg, badBody("unknown provider %q; there are %s", req.Provider, strings.Join(slices.Sorted(maps.Keys(SecretProviders)), ", "))
	}
	if len(req.Bindings) > 0 || len(req.Env) > 0 || req.Placeholder != "" {
		return cfg, badBody("provider can't be used with bindings, env or placeholder: it says them all")
	}
	return cfg, nil
}

func (s *Server) handleAdminPutSecret(w http.ResponseWriter, r *http.Request, owner string) {
	var req proto.PutSecretRequest
	err := decodeBody(r, &req)
	var cfg SecretConfig
	if err == nil {
		cfg, err = secretConfig(req)
	}
	if err == nil {
		err = s.newOwner(r.Context(), owner)
	}
	var sec store.Secret
	if err == nil {
		sec, err = s.writeSecret(r, owner, cfg, req.Value, req.IfVersion)
	}
	var out proto.AdminSecret
	if err == nil {
		out, err = s.oneSecret(r.Context(), sec)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	status := http.StatusOK
	if sec.Version == 1 {
		status = http.StatusCreated
	}
	writeJSON(w, status, out)
}

// writeSecret stores the secret of the path, over the version want.
func (s *Server) writeSecret(r *http.Request, owner string, cfg SecretConfig, value string, want *int64) (store.Secret, error) {
	if len(value) > maxSecretValue {
		return store.Secret{}, badBody("value must be at most %d bytes", maxSecretValue)
	}
	sec, err := sealSecret(s.secretKey, owner, r.PathValue("secret"), cfg, value)
	if err != nil {
		return sec, badBody("%v", err) // it doesn't have the value
	}
	// While the value before is there to match with.
	if err := s.matchSecrets(r.Context(), owner); err != nil {
		return sec, err
	}
	sec, err = s.cfg.Store.WriteSecret(r.Context(), sec, want)
	if errors.Is(err, store.ErrConflict) {
		return sec, &apiError{code: http.StatusConflict, kind: proto.CodeVersionConflict, msg: "the secret has another version than if_version; read it again"}
	}
	if err != nil {
		return sec, s.storeErr(err)
	}
	s.kickOwners()
	return sec, nil
}

// valueTries is how often a new value is written over a secret that changes at
// the same time.
const valueTries = 5

func (s *Server) handleAdminPutSecretValue(w http.ResponseWriter, r *http.Request, owner string) {
	var req proto.PutSecretValueRequest
	if err := decodeBody(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	sec, err := s.newValue(r, owner, req)
	var out proto.AdminSecret
	if err == nil {
		out, err = s.oneSecret(r.Context(), sec)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) newValue(r *http.Request, owner string, req proto.PutSecretValueRequest) (store.Secret, error) {
	for try := 1; ; try++ {
		old, ok, err := s.ownerSecret(r, owner)
		if err != nil {
			return old, err
		}
		if !ok {
			return old, errNoSecret
		}
		cfg, _, err := openSecret(s.secretKey, old)
		if err != nil {
			return old, &apiError{code: http.StatusConflict, msg: "what this secret is for can't be read any more; write all of it again"}
		}
		want := &old.Version // where it goes was read with that one
		if req.IfVersion != nil {
			want = req.IfVersion
			if *want != old.Version {
				return old, &apiError{code: http.StatusConflict, kind: proto.CodeVersionConflict, msg: "the secret has another version than if_version; read it again"}
			}
		}
		sec, err := s.writeSecret(r, owner, cfg, req.Value, want)
		if ae := (*apiError)(nil); errors.As(err, &ae) && ae.kind == proto.CodeVersionConflict && req.IfVersion == nil && try < valueTries {
			continue
		}
		return sec, err
	}
}

func (s *Server) handleAdminDeleteSecret(w http.ResponseWriter, r *http.Request, owner string) {
	force, err := queryBool(r, "force")
	if err == nil && !force {
		err = s.secretFree(r, owner)
	}
	if err == nil {
		err = s.matchSecrets(r.Context(), owner)
	}
	if err == nil {
		err = s.cfg.Store.DeleteSecret(r.Context(), owner, r.PathValue("secret"))
		if errors.Is(err, store.ErrNotFound) {
			err = errNoSecret
		} else if err != nil {
			err = s.storeErr(err)
		}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.kickOwners()
	w.WriteHeader(http.StatusNoContent)
}

// secretFree refuses a secret that an API key which works was given, or that a
// sandbox uses.
func (s *Server) secretFree(r *http.Request, owner string) error {
	name := r.PathValue("secret")
	if _, ok, err := s.ownerSecret(r, owner); err != nil {
		return err
	} else if !ok {
		return errNoSecret
	}
	keys, err := s.cfg.Store.ListOwnerAPIKeys(r.Context(), owner)
	if err != nil {
		return s.storeErr(err)
	}
	for _, k := range keys {
		// A policy that can't be read may name it.
		if p, err := ParseKeyPolicy(k.Policy); k.RevokedAt == nil && (err != nil || p != nil && slices.Contains(p.Secrets, name)) {
			return &apiError{code: http.StatusConflict, kind: proto.CodeSecretInUse, msg: fmt.Sprintf("the API key %s may use this secret; force=true deletes it anyway", k.ID)}
		}
	}
	if err := s.matchSecrets(r.Context(), owner); err != nil {
		return err
	}
	ro, err := s.cfg.Store.SecretRollout(r.Context(), owner, name, 1)
	if err != nil {
		return s.storeErr(err)
	}
	if ro.Sandboxes > 0 {
		return &apiError{code: http.StatusConflict, kind: proto.CodeSecretInUse, msg: fmt.Sprintf("%d sandboxes use this secret, and would get 403 where it goes; force=true deletes it anyway", ro.Sandboxes)}
	}
	return nil
}

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// checkClashes refuses credentials that a sandbox can't have together: only
// one can be sent in a header of a host, and a variable has one placeholder.
func checkClashes(creds []proto.Credential) error {
	if err := checkAccountHosts(creds); err != nil {
		return err
	}
	for i, c := range creds {
		for _, o := range creds[:i] {
			if strings.EqualFold(o.Header, c.Header) && egress.Overlap(o.Domain, c.Domain) {
				return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("credentials: two of them set %s, for %s and for %s; name only one", c.Header, o.Domain, c.Domain)}
			}
			for name, placeholder := range c.Env {
				if other, ok := o.Env[name]; ok && other != placeholder {
					return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("credentials: two secrets have different placeholders for the variable %s; name only one", name)}
				}
			}
		}
	}
	return nil
}

// checkEnv refuses a variable of a secret that p attaches: whoever sends it
// likely means the real value, which must not get into the sandbox.
func checkEnv(env map[string]string, p *proto.EgressPolicy) error {
	if p == nil {
		return nil
	}
	for _, c := range p.Credentials {
		for name := range c.Env {
			if _, ok := env[name]; ok {
				return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("env: %s belongs to a secret of this sandbox, which gets a placeholder in it; leave it out of env", name)}
			}
		}
	}
	return nil
}

func (c SecretConfig) info(name string) proto.SecretInfo {
	info := proto.SecretInfo{Name: name, Env: append([]string{}, c.Env...)}
	for _, b := range c.Bindings {
		info.Bindings = append(info.Bindings, proto.CredentialInfo{Domain: b.Domain, Header: b.Header})
	}
	return info
}

// ImportSecret stores for owner a secret of another server, whose cluster
// secret is from. It goes to the same places as there.
func (s *Server) ImportSecret(ctx context.Context, from string, sec store.Secret, owner string) (proto.SecretInfo, error) {
	key := derivedKey(from, secretKeyLabel)
	cfg, _, err := openSecret(key, sec)
	if err != nil {
		return proto.SecretInfo{}, fmt.Errorf("the secret %q can't be read with this cluster secret", sec.Name)
	}
	plain, err := cluster.Decrypt(key, sec.Value)
	if err != nil {
		return proto.SecretInfo{}, err
	}
	var in sealedSecret
	if err := json.Unmarshal([]byte(plain), &in); err != nil {
		return proto.SecretInfo{}, fmt.Errorf("the secret %q can't be read", sec.Name)
	}
	in.Owner, sec.OwnerID = owner, owner
	b, err := json.Marshal(in)
	if err != nil {
		return proto.SecretInfo{}, err
	}
	if sec.Value, err = cluster.Encrypt(s.secretKey, string(b)); err != nil {
		return proto.SecretInfo{}, err
	}
	return cfg.info(sec.Name), s.cfg.Store.PutSecret(ctx, sec)
}

// handleListSecrets lists the secrets the caller can name. One that can't be
// read is left out, since what its row says of it can't be trusted.
func (s *Server) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	out := []proto.SecretInfo{}
	if c.policy != nil && len(c.policy.Secrets) == 0 {
		writeJSON(w, http.StatusOK, out)
		return
	}
	all, err := s.cfg.Store.ListSecrets(r.Context(), c.owner)
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	for _, sec := range all {
		if sec.OwnerID != c.owner || c.policy != nil && !slices.Contains(c.policy.Secrets, sec.Name) {
			continue
		}
		cfg, _, err := openSecret(s.secretKey, sec)
		if err != nil {
			s.log.Error("a secret can't be read; was the cluster secret changed?", "owner", c.owner, "secret", sec.Name, "err", err)
			continue
		}
		out = append(out, cfg.info(sec.Name))
	}
	writeJSON(w, http.StatusOK, out)
}

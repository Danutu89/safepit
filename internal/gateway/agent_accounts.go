package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Accounts for coding agents: logins that a service made and renews
// (internal/authbundle/accounts.go). One is a secret with a name of its own
// kind, "claude/work", and gets to sandboxes, and to those that have it when it
// is renewed, as a named secret does: as credentials in their egress policy.
// Nothing gives a token back.

// accountConfig is store.Secret.Config of an account.
type accountConfig struct {
	AccountID string     `json:"account_id,omitempty"`
	Email     string     `json:"email,omitempty"`
	Plan      string     `json:"plan,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func (c accountConfig) with(token string) authbundle.Account {
	return authbundle.Account{Token: token, AccountID: c.AccountID, Email: c.Email, Plan: c.Plan}
}

func isAccount(secret string) bool {
	_, _, ok := store.CutAgentAccount(secret)
	return ok
}

func sealAccount(key, owner, agent, name string, cfg accountConfig, token string) (store.Secret, error) {
	if err := checkSecretName(name); err != nil {
		return store.Secret{}, fmt.Errorf("account name %q: use up to 64 letters, digits, '_', '-' and '.', starting with a letter or a digit", name)
	}
	if err := cfg.with(token).Check(agent); err != nil {
		return store.Secret{}, err
	}
	conf, err := json.Marshal(cfg)
	if err != nil {
		return store.Secret{}, err
	}
	sec := store.Secret{OwnerID: owner, Name: store.AgentAccountName(agent, name), Config: string(conf)}
	plain, err := json.Marshal(sealedSecret{Owner: owner, Name: sec.Name, Config: sec.Config, Value: []byte(token)})
	if err != nil {
		return store.Secret{}, err
	}
	sec.Value, err = cluster.Encrypt(key, string(plain))
	return sec, err
}

func openAccount(key string, sec store.Secret) (cfg accountConfig, token string, err error) {
	plain, err := cluster.Decrypt(key, sec.Value)
	if err != nil {
		return cfg, "", err
	}
	var in sealedSecret
	if json.Unmarshal([]byte(plain), &in) != nil || in.Owner != sec.OwnerID || in.Name != sec.Name || in.Config != sec.Config {
		return cfg, "", errors.New("it was stored for another owner or name")
	}
	dec := json.NewDecoder(strings.NewReader(sec.Config))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, "", errors.New("a newer version stored it")
	}
	agent, _, _ := store.CutAgentAccount(sec.Name)
	return cfg, string(in.Value), cfg.with(string(in.Value)).Check(agent)
}

// accountCredentials is credentials for an account.
func (s *Server) accountCredentials(sec store.Secret) ([]proto.Credential, error) {
	cfg, token, err := openAccount(s.secretKey, sec)
	if err != nil {
		return nil, err
	}
	agent, _, _ := store.CutAgentAccount(sec.Name)
	creds := cfg.with(token).Credentials(agent)
	for i := range creds {
		creds[i].Secret = sec.Name
	}
	return creds, nil
}

// secretsFor are the secrets of owner, with the accounts if one is in names.
func (s *Server) secretsFor(ctx context.Context, owner string, names []string) ([]store.Secret, error) {
	all, err := s.cfg.Store.ListSecrets(ctx, owner)
	if err != nil || !slices.ContainsFunc(names, isAccount) {
		return all, err
	}
	accounts, err := s.cfg.Store.ListAgentAccounts(ctx, owner)
	for _, a := range accounts {
		all = append(all, a.Secret)
	}
	return all, err
}

// ---- in a sandbox ----

// accountsIn are the accounts in a policy.
func accountsIn(p *proto.EgressPolicy) []proto.SandboxAccount {
	var out []proto.SandboxAccount
	for _, name := range secretNames(p) {
		if agent, account, ok := store.CutAgentAccount(name); ok {
			out = append(out, proto.SandboxAccount{Agent: agent, Account: account})
		}
	}
	return out
}

// accountsOf are those of the policy on the record of sb.
func accountsOf(sb store.Sandbox) []proto.SandboxAccount {
	if !strings.Contains(sb.EgressPolicy, `"secret":`) {
		return nil
	}
	var p proto.EgressPolicy
	if json.Unmarshal([]byte(sb.EgressPolicy), &p) != nil {
		return nil // sealedPolicy says so in the log
	}
	return accountsIn(&p)
}

func ofAccount(c proto.Credential) bool { return isAccount(c.Secret) }

// withAccounts is p with accounts in the place of those that it has.
func withAccounts(p *proto.EgressPolicy, accounts []proto.Credential) *proto.EgressPolicy {
	q := proto.EgressPolicy{}
	if p != nil {
		q = *p
	}
	q.Credentials = append(slices.DeleteFunc(slices.Clone(q.Credentials), ofAccount), accounts...)
	return &q
}

// keepAccounts is next, which a request made of cur, with the accounts of cur:
// they aren't part of what a client reads and writes as egress.
func keepAccounts(cur, next *proto.EgressPolicy) *proto.EgressPolicy {
	if cur == nil {
		return next
	}
	accounts := slices.DeleteFunc(slices.Clone(cur.Credentials), func(c proto.Credential) bool { return !ofAccount(c) })
	if len(accounts) == 0 {
		return next
	}
	return withAccounts(next, accounts)
}

// agentAuth finds what the entries of agent_auth name: accounts, as
// credentials, and the agents whose login (sp agent login) is meant, for
// authFor.
func (s *Server) agentAuth(ctx context.Context, c caller, entries []string) (creds []proto.Credential, logins []string, err error) {
	if len(entries) == 0 {
		return nil, nil, nil
	}
	list, err := s.cfg.Store.ListAgentAccounts(ctx, c.owner)
	if err != nil {
		return nil, nil, s.storeErr(err)
	}
	var seen []string
	for _, e := range entries {
		agent, name, named := strings.Cut(e, "=")
		_, old := authbundle.Get(agent)
		if !old && !slices.Contains(authbundle.AccountAgents(), agent) {
			return nil, nil, badBody("agent_auth: unknown agent %q (there are: %s)", agent, strings.Join(allAgents(), ", "))
		}
		if slices.Contains(seen, agent) {
			return nil, nil, badBody("agent_auth: agent %q is there twice", agent)
		}
		seen = append(seen, agent)
		a, err := pickAccount(list, agent, name, named)
		if err != nil {
			return nil, nil, err
		}
		if a == nil && old {
			logins = append(logins, agent)
			continue
		}
		if c.policy != nil && (a == nil || !slices.Contains(c.policy.AgentAccounts, strings.Replace(a.Name, "/", "=", 1))) {
			return nil, nil, &apiError{code: http.StatusForbidden, msg: fmt.Sprintf("agent_auth: this API key can't use the account %s", e)}
		}
		if a == nil {
			return nil, nil, &apiError{code: http.StatusNotFound, msg: "agent_auth: there is no account for " + agent}
		}
		got, err := s.credentials(a.Secret)
		if err != nil {
			s.log.Error("an agent account can't be read; was the cluster secret changed?", "owner", c.owner, "account", a.Name, "err", err)
			return nil, nil, &apiError{code: http.StatusConflict, msg: fmt.Sprintf("the account %s can't be read; it has to be stored again", e)}
		}
		creds = append(creds, got...)
	}
	return creds, logins, nil
}

func allAgents() []string {
	l := append(authbundle.Names(), authbundle.AccountAgents()...)
	slices.Sort(l)
	return slices.Compact(l)
}

// pickAccount returns nil when nobody has an account for agent and none was
// named.
func pickAccount(list []store.AgentAccount, agent, name string, named bool) (*store.AgentAccount, error) {
	var of []store.AgentAccount
	for _, a := range list {
		if x, n, _ := store.CutAgentAccount(a.Name); x == agent {
			if named && n == name || !named && a.Default {
				return &a, nil
			}
			of = append(of, a)
		}
	}
	switch {
	case named:
		return nil, &apiError{code: http.StatusNotFound, msg: fmt.Sprintf("agent_auth: there is no account %s=%s", agent, name)}
	case len(of) == 1:
		return &of[0], nil
	case len(of) > 1:
		return nil, &apiError{code: http.StatusConflict, kind: proto.CodeAccountAmbiguous, msg: fmt.Sprintf("agent_auth: there are %d accounts for %s and none is the default: name one, as %s=NAME", len(of), agent, agent)}
	}
	return nil, nil
}

// keyAccounts are the credentials of the accounts that a key with a policy may
// use. One that is gone, or can't be read, gives it nothing.
func (s *Server) keyAccounts(ctx context.Context, c caller) ([]proto.Credential, error) {
	if len(c.policy.AgentAccounts) == 0 {
		return nil, nil
	}
	list, err := s.cfg.Store.ListAgentAccounts(ctx, c.owner)
	if err != nil {
		return nil, s.storeErr(err)
	}
	var out []proto.Credential
	for _, a := range list {
		if slices.Contains(c.policy.AgentAccounts, strings.Replace(a.Name, "/", "=", 1)) {
			if creds, err := s.credentials(a.Secret); err == nil {
				out = append(out, creds...)
			}
		}
	}
	return out, nil
}

// canHoldAccounts leaves the nodes that know what to do with accounts, if p has
// one.
func canHoldAccounts(p *proto.EgressPolicy, nodes []store.Node) ([]store.Node, error) {
	if len(accountsIn(p)) == 0 {
		return nodes, nil
	}
	able := slices.DeleteFunc(slices.Clone(nodes), func(n store.Node) bool { return !nodeCan(n, proto.NodeFeatureAgentAccounts) })
	if len(able) == 0 && len(nodes) > 0 {
		return nil, errNoAccountNode
	}
	return able, nil
}

var errNoAccountNode = &apiError{code: http.StatusConflict, kind: proto.CodeNodeTooOld, msg: "no node is new enough for agent accounts; update the nodes"}

func (s *Server) handleSetAgentAuth(w http.ResponseWriter, r *http.Request) {
	sb, err := s.setAgentAuth(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, callerOf(r).show(sb))
}

func (s *Server) setAgentAuth(r *http.Request) (store.Sandbox, error) {
	ctx, c, id := r.Context(), callerOf(r), r.PathValue("id")
	sb, _, err := s.findForEgress(ctx, c, id)
	if err != nil {
		return sb, err
	}
	var req proto.AgentAuthRequest
	if err := decodeBody(r, &req); err != nil {
		return sb, err
	}
	if req.AgentAuth == nil {
		return sb, badBody("agent_auth is needed; an empty list removes all accounts")
	}
	unlock, err := s.lockEgress(ctx, id)
	if err != nil {
		return sb, err
	}
	defer unlock()
	_, err = s.replaceEgress(ctx, c, id, func(cur *proto.EgressPolicy) (*proto.EgressPolicy, error) {
		if cur == nil {
			return nil, errPolicyUnknown(http.StatusConflict)
		}
		accounts, logins, err := s.agentAuth(ctx, c, req.AgentAuth)
		if err != nil {
			return nil, err
		}
		if len(logins) > 0 {
			return nil, &apiError{code: http.StatusConflict, msg: "agent_auth: there is no account for " + logins[0] + ", and a login of sp agent login can only be given to a new sandbox"}
		}
		if len(accounts) > 0 {
			n, err := s.cfg.Store.GetNode(ctx, sb.NodeID)
			if err != nil {
				return nil, s.storeErr(err)
			}
			if !nodeCan(n, proto.NodeFeatureAgentAccounts) {
				return nil, &apiError{code: http.StatusConflict, kind: proto.CodeNodeTooOld, msg: "node " + n.ID + ", which has this sandbox, is too old for agent accounts; update it"}
			}
		}
		next := withAccounts(cur, accounts)
		return next, checkClashes(next.Credentials)
	})
	if err != nil {
		return sb, err
	}
	return s.ownSandbox(ctx, c, id)
}

// checkAccountHosts refuses other credentials where an account goes: the login
// is all or nothing.
func checkAccountHosts(creds []proto.Credential) error {
	for _, a := range creds {
		if !ofAccount(a) {
			continue
		}
		for _, o := range creds {
			if o.Secret != a.Secret && (o.Domain == "*" || egress.Overlap(o.Domain, a.Domain)) {
				agent, _, _ := store.CutAgentAccount(a.Secret)
				return badBody("a credential for %s can't go with the account for %s, which is used there; use only one of them", o.Domain, agent)
			}
		}
	}
	return nil
}

// ---- for the owner's clients ----

func (s *Server) handleListAgentAccounts(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	list, err := s.cfg.Store.ListAgentAccounts(r.Context(), c.owner)
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	out := []proto.AgentAccountInfo{}
	for _, a := range list {
		if c.policy != nil && !slices.Contains(c.policy.AgentAccounts, strings.Replace(a.Name, "/", "=", 1)) {
			continue
		}
		cfg, _, err := openAccount(s.secretKey, a.Secret)
		if err != nil {
			s.log.Error("an agent account can't be read; was the cluster secret changed?", "owner", c.owner, "account", a.Name, "err", err)
			continue
		}
		agent, name, _ := store.CutAgentAccount(a.Name)
		out = append(out, proto.AgentAccountInfo{Agent: agent, Name: name, Default: a.Default, ExpiresAt: cfg.ExpiresAt, UpdatedAt: a.UpdatedAt.UTC()})
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- admin ----

func (s *Server) adminAccount(a store.AgentAccount) proto.AgentAccount {
	agent, name, _ := store.CutAgentAccount(a.Name)
	out := proto.AgentAccount{OwnerID: a.OwnerID, Agent: agent, Name: name, Default: a.Default, Version: a.Version, CreatedAt: a.CreatedAt.UTC(), UpdatedAt: a.UpdatedAt.UTC()}
	cfg, _, err := openAccount(s.secretKey, a.Secret)
	if err != nil {
		s.log.Error("an agent account can't be read; was the cluster secret changed?", "owner", a.OwnerID, "account", a.Name, "err", err)
		out.Unreadable = true
		return out
	}
	out.AccountID, out.Email, out.Plan, out.ExpiresAt = cfg.AccountID, cfg.Email, cfg.Plan, cfg.ExpiresAt
	return out
}

func (s *Server) handleAdminAccounts(w http.ResponseWriter, r *http.Request, owner string) {
	list, err := s.cfg.Store.ListAgentAccounts(r.Context(), owner)
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	out := make([]proto.AgentAccount, len(list))
	for i, a := range list {
		out[i] = s.adminAccount(a)
	}
	writeJSON(w, http.StatusOK, out)
}

var errNoAccount = &apiError{code: http.StatusNotFound, msg: "this owner has no such account"}

// ownerAccount is the account of the path.
func (s *Server) ownerAccount(r *http.Request, owner string) (store.AgentAccount, error) {
	list, err := s.cfg.Store.ListAgentAccounts(r.Context(), owner)
	if err != nil {
		return store.AgentAccount{}, s.storeErr(err)
	}
	name := store.AgentAccountName(r.PathValue("agent"), r.PathValue("name"))
	if i := slices.IndexFunc(list, func(a store.AgentAccount) bool { return a.Name == name }); i >= 0 {
		return list[i], nil
	}
	return store.AgentAccount{}, errNoAccount
}

// answerAccount answers with a and how far it got.
func (s *Server) answerAccount(w http.ResponseWriter, r *http.Request, status int, a store.AgentAccount, err error) {
	var out proto.AgentAccount
	if err == nil {
		out = s.adminAccount(a)
		out.Rollout, err = s.rollout(r.Context(), a.Secret)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, status, out)
}

func (s *Server) handleAdminAccount(w http.ResponseWriter, r *http.Request, owner string) {
	a, err := s.ownerAccount(r, owner)
	s.answerAccount(w, r, http.StatusOK, a, err)
}

func (s *Server) handleAdminPutAccount(w http.ResponseWriter, r *http.Request, owner string) {
	var req proto.PutAgentAccountRequest
	err := decodeBody(r, &req)
	if err == nil {
		err = s.newOwner(r.Context(), owner)
	}
	var a store.AgentAccount
	if err == nil {
		a, err = s.writeAccount(r, owner, accountConfig{req.AccountID, req.Email, req.Plan, req.ExpiresAt}, req.Token, req.IfVersion, req.Default != nil && *req.Default)
	}
	status := http.StatusOK
	if a.Version == 1 {
		status = http.StatusCreated
	}
	s.answerAccount(w, r, status, a, err)
}

func (s *Server) writeAccount(r *http.Request, owner string, cfg accountConfig, token string, want *int64, makeDefault bool) (store.AgentAccount, error) {
	var a store.AgentAccount
	if len(token) > maxSecretValue {
		return a, badBody("token must be at most %d bytes", maxSecretValue)
	}
	if cfg.ExpiresAt != nil {
		at := cfg.ExpiresAt.UTC()
		cfg.ExpiresAt = &at
	}
	sec, err := sealAccount(s.secretKey, owner, r.PathValue("agent"), r.PathValue("name"), cfg, token)
	if err != nil {
		return a, badBody("%v", err) // it doesn't have the token
	}
	a, err = s.cfg.Store.WriteAgentAccount(r.Context(), sec, want, makeDefault)
	if errors.Is(err, store.ErrConflict) {
		return a, errAccountVersion
	}
	if err != nil {
		return a, s.storeErr(err)
	}
	s.kickOwners()
	return a, nil
}

var errAccountVersion = &apiError{code: http.StatusConflict, kind: proto.CodeVersionConflict, msg: "the account has another version than if_version; read it again"}

func (s *Server) handleAdminUpdateAccount(w http.ResponseWriter, r *http.Request, owner string) {
	var req proto.UpdateAgentAccountRequest
	err := decodeBody(r, &req)
	switch {
	case err != nil:
	case req == proto.UpdateAgentAccountRequest{IfVersion: req.IfVersion}:
		err = badBody("nothing to change: send at least one of token, account_id, email, plan, expires_at, default")
	case req.Default != nil && !*req.Default:
		err = badBody("default can only be true; to take it from this account, give it to another")
	}
	var a store.AgentAccount
	if err == nil {
		a, err = s.updateAccount(r, owner, req)
	}
	s.answerAccount(w, r, http.StatusOK, a, err)
}

func (s *Server) updateAccount(r *http.Request, owner string, req proto.UpdateAgentAccountRequest) (store.AgentAccount, error) {
	for try := 1; ; try++ {
		old, err := s.ownerAccount(r, owner)
		if err != nil {
			return old, err
		}
		if req.IfVersion != nil && *req.IfVersion != old.Version {
			return old, errAccountVersion
		}
		cfg, token, err := openAccount(s.secretKey, old.Secret)
		if err != nil {
			return old, &apiError{code: http.StatusConflict, msg: "this account can't be read any more; write all of it again"}
		}
		for _, f := range []struct{ to, from *string }{{&token, req.Token}, {&cfg.AccountID, req.AccountID}, {&cfg.Email, req.Email}, {&cfg.Plan, req.Plan}} {
			if f.from != nil {
				*f.to = *f.from
			}
		}
		if req.ExpiresAt != nil {
			cfg.ExpiresAt = req.ExpiresAt
		}
		a, err := s.writeAccount(r, owner, cfg, token, &old.Version, req.Default != nil)
		if err == errAccountVersion && req.IfVersion == nil && try < valueTries {
			continue // the rest of it was read with that one
		}
		return a, err
	}
}

func (s *Server) handleAdminDeleteAccount(w http.ResponseWriter, r *http.Request, owner string) {
	force, err := queryBool(r, "force")
	name := store.AgentAccountName(r.PathValue("agent"), r.PathValue("name"))
	if err == nil && !force {
		err = s.accountFree(r, owner, name)
	}
	if err == nil {
		err = s.cfg.Store.DeleteAgentAccount(r.Context(), owner, name)
		if errors.Is(err, store.ErrNotFound) {
			err = errNoAccount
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

// accountFree refuses an account that an API key which works was given, or that
// a sandbox uses.
func (s *Server) accountFree(r *http.Request, owner, name string) error {
	if _, err := s.ownerAccount(r, owner); err != nil {
		return err
	}
	inUse := func(format string, args ...any) error {
		return &apiError{code: http.StatusConflict, kind: proto.CodeAccountInUse, msg: fmt.Sprintf(format, args...) + "; force=true deletes it anyway"}
	}
	keys, err := s.cfg.Store.ListOwnerAPIKeys(r.Context(), owner)
	if err != nil {
		return s.storeErr(err)
	}
	for _, k := range keys {
		// A policy that can't be read may name it.
		if p, err := ParseKeyPolicy(k.Policy); k.RevokedAt == nil && (err != nil || p != nil && slices.Contains(p.AgentAccounts, strings.Replace(name, "/", "=", 1))) {
			return inUse("the API key %s may use this account", k.ID)
		}
	}
	ro, err := s.cfg.Store.SecretRollout(r.Context(), owner, name, 1)
	if err != nil {
		return s.storeErr(err)
	}
	if ro.Sandboxes > 0 {
		return inUse("%d sandboxes use this account, and their agent would get 403", ro.Sandboxes)
	}
	return nil
}

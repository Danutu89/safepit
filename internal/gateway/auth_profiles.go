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

// Auth profiles: the sessions of the coding agents their owners logged in to
// with a subscription (sp agent login). The official client of each agent makes
// the session and renews it, in a sandbox. Here it is only kept, encrypted,
// and given to the sandboxes that ask for it. Nothing here looks inside one,
// talks to a vendor, or gives a session back through the API.

// authKeyLabel keeps this key apart from the others made from the same secret.
const authKeyLabel = "sp agent auth profiles encryption v1"

const (
	// authCallTimeout bounds reading or removing one session in a sandbox.
	authCallTimeout = 10 * time.Second
	// authSaveEvery is how often the renewed sessions are saved, at most.
	authSaveEvery = time.Minute
	// loginTimeoutSec is how long a login may take.
	loginTimeoutSec = 600
	maxSetupToken   = 4 << 10
)

// authProfile is what a profile's blob holds. The owner and the agent are in it
// so that a blob is worth nothing in another row.
type authProfile struct {
	Owner string `json:"owner"`
	// Gen names the login. A sandbox started with an earlier one must not
	// overwrite it.
	Gen    string           `json:"gen"`
	Bundle proto.AuthBundle `json:"bundle"`
}

func (s *Server) sealAuth(p authProfile) (string, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return cluster.Encrypt(s.authKey, string(b))
}

func (s *Server) openAuth(rec store.AuthProfile) (authProfile, error) {
	var p authProfile
	text, err := cluster.Decrypt(s.authKey, rec.Blob)
	if err == nil {
		err = json.Unmarshal([]byte(text), &p)
	}
	if err == nil && (p.Owner != rec.OwnerID || p.Bundle.Agent != rec.Agent) {
		err = errors.New("it is another profile's")
	}
	return p, err
}

// authProfile returns the login of owner to agent.
func (s *Server) authProfile(ctx context.Context, owner, agent string) (authProfile, error) {
	rec, err := s.cfg.Store.GetAuthProfile(ctx, owner, agent)
	if errors.Is(err, store.ErrNotFound) {
		return authProfile{}, &apiError{code: http.StatusNotFound, msg: fmt.Sprintf("no login for %s; run: sp agent login %s", agent, agent)}
	}
	if err != nil {
		return authProfile{}, s.storeErr(err)
	}
	p, err := s.openAuth(rec)
	if err != nil {
		s.log.ErrorContext(ctx, "an auth profile can't be read; was the cluster secret changed?", "agent", agent, "err", err)
		return authProfile{}, &apiError{code: http.StatusConflict, msg: fmt.Sprintf("the login for %s can't be read by this server; run: sp agent login %s", agent, agent)}
	}
	return p, nil
}

// ---- in a sandbox ----

// sandboxAuth is an agent a sandbox was given. Gen is the login it has, empty
// when it was made to log in.
type sandboxAuth struct{ agent, gen string }

func sandboxAuths(sb store.Sandbox) []sandboxAuth {
	var out []sandboxAuth
	for _, e := range strings.Split(sb.AgentAuth, ",") {
		if agent, gen, _ := strings.Cut(e, ":"); agent != "" {
			out = append(out, sandboxAuth{agent, gen})
		}
	}
	return out
}

func authAgents(sb store.Sandbox) []string {
	var out []string
	for _, a := range sandboxAuths(sb) {
		out = append(out, a.agent)
	}
	return out
}

func encodeAuths(l []sandboxAuth) string {
	out := make([]string, len(l))
	for i, a := range l {
		out[i] = a.agent + ":" + a.gen
	}
	return strings.Join(out, ",")
}

// authFor returns the logins of c's owner for a new sandbox.
func (s *Server) authFor(ctx context.Context, c caller, agents []string) ([]sandboxAuth, error) {
	if len(agents) == 0 {
		return nil, nil
	}
	if c.policy != nil {
		return nil, errAuthNeedsFullKey
	}
	if err := authbundle.CheckNames(agents); err != nil {
		return nil, &apiError{code: http.StatusBadRequest, msg: "agent_auth: " + err.Error()}
	}
	var out []sandboxAuth
	for _, name := range agents {
		p, err := s.authProfile(ctx, c.owner, name)
		if err != nil {
			return nil, err
		}
		out = append(out, sandboxAuth{name, p.Gen})
	}
	return out, nil
}

var errAuthNeedsFullKey = &apiError{code: http.StatusForbidden, msg: "agent logins need an API key without a policy"}

// authEgress is p with what the agents need to reach.
func authEgress(p *proto.EgressPolicy, auths []sandboxAuth) (*proto.EgressPolicy, error) {
	if len(auths) == 0 {
		return p, nil
	}
	q := proto.EgressPolicy{}
	if p != nil {
		q = *p
	}
	q.AllowDomains = slices.Clone(q.AllowDomains)
	for _, a := range auths {
		for _, d := range authDomains(a.agent) {
			if !slices.Contains(q.AllowDomains, d) {
				q.AllowDomains = append(q.AllowDomains, d)
			}
		}
	}
	return &q, checkAuthEgress(&q, auths)
}

func authDomains(agent string) []string {
	a, _ := authbundle.Get(agent)
	d, _ := egress.Preset(a.Preset)
	return d
}

// checkAuthEgress refuses a credential for a domain an agent uses its login on:
// the proxy would open that traffic and put the credential over the session.
func checkAuthEgress(p *proto.EgressPolicy, auths []sandboxAuth) error {
	for _, a := range auths {
		for _, d := range authDomains(a.agent) {
			for _, c := range p.Credentials {
				if c.Domain == "*" || egress.Overlap(c.Domain, d) {
					return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("a credential for %s can't go with agent_auth %s, which is logged in there; use only one of them", c.Domain, a.agent)}
				}
			}
		}
	}
	return nil
}

// lendAuth returns the sessions for sb, whose record is in the store already:
// from then on a logout sees it, and an exclusive login is held by it.
func (s *Server) lendAuth(ctx context.Context, sb store.Sandbox) ([]proto.AuthBundle, error) {
	var out []proto.AuthBundle
	for _, a := range sandboxAuths(sb) {
		if a.gen == "" {
			out = append(out, proto.AuthBundle{Agent: a.agent})
			continue
		}
		if agent, _ := authbundle.Get(a.agent); agent.Exclusive {
			err := s.cfg.Store.AcquireAuthLease(ctx, sb.OwnerID, a.agent, sb.ID)
			if errors.Is(err, store.ErrConflict) {
				msg := a.agent + " is in use in another sandbox, and its login works in one at a time; delete that sandbox"
				if a.agent == "codex" {
					msg += ", or use an API key: sp secret set openai --provider openai"
				}
				return nil, &apiError{code: http.StatusConflict, msg: msg}
			}
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.storeErr(err)
			}
		}
		p, err := s.authProfile(ctx, sb.OwnerID, a.agent)
		if err != nil {
			return nil, err
		}
		if p.Gen != a.gen {
			return nil, &apiError{code: http.StatusConflict, msg: "the login for " + a.agent + " was replaced meanwhile, try again"}
		}
		out = append(out, p.Bundle)
	}
	return out, nil
}

func authPath(sb store.Sandbox, agent string) string {
	return "/internal/v1/sandboxes/" + sb.ID + "/auth/" + agent
}

// readAuth returns the session of agent as sb has it now.
func (s *Server) readAuth(ctx context.Context, nc *nodeConn, sb store.Sandbox, agent string) (proto.AuthBundle, error) {
	ctx, cancel := context.WithTimeout(ctx, authCallTimeout)
	defer cancel()
	var b proto.AuthBundle
	if err := nc.do(ctx, http.MethodGet, authPath(sb, agent), nil, &b); err != nil {
		return b, err
	}
	if b.Agent != agent {
		return b, errors.New("the node answered with the session of another agent")
	}
	// A time ahead of now would win over every renewal after it.
	now := time.Now().UTC()
	for name, f := range b.Files {
		if f.ModTime.After(now) {
			f.ModTime = now
			b.Files[name] = f
		}
	}
	return b, authbundle.Check(b)
}

// saveAuth keeps what the agents of sb renewed since: the session from before
// may be worth nothing by now. A failure is only logged.
func (s *Server) saveAuth(ctx context.Context, nc *nodeConn, sb store.Sandbox) {
	if sb.State == proto.StateCreating || sb.State == proto.StateError || sb.State == proto.StateLost {
		return
	}
	for _, a := range sandboxAuths(sb) {
		if a.gen == "" {
			continue
		}
		b, err := s.readAuth(ctx, nc, sb, a.agent)
		if err == nil && len(b.Files) > 0 { // without any it was logged out there
			err = s.keepAuth(ctx, sb, a, b)
		}
		var ae *apiError
		if err != nil && !(errors.As(err, &ae) && ae.code == http.StatusNotFound) {
			s.log.WarnContext(ctx, "the session of an agent was not saved", "sandbox", sb.ID, "agent", a.agent, "err", err)
		}
	}
}

// keepAuth stores b, which sb has now, when it is newer than what is stored of
// the same login.
func (s *Server) keepAuth(ctx context.Context, sb store.Sandbox, a sandboxAuth, b proto.AuthBundle) error {
	agent, _ := authbundle.Get(a.agent)
	for try := 0; ; try++ {
		rec, err := s.cfg.Store.GetAuthProfile(ctx, sb.OwnerID, a.agent)
		if errors.Is(err, store.ErrNotFound) {
			return nil // logged out
		}
		if err != nil {
			return err
		}
		p, err := s.openAuth(rec)
		if err != nil {
			return err
		}
		if p.Gen != a.gen || agent.Exclusive && rec.LeaseSandboxID != sb.ID ||
			!authbundle.ModTime(b).After(authbundle.ModTime(p.Bundle)) {
			return nil
		}
		p.Bundle = b
		blob, err := s.sealAuth(p)
		if err != nil {
			return err
		}
		err = s.cfg.Store.ReplaceAuthBlob(ctx, sb.OwnerID, a.agent, rec.Blob, blob, time.Now().UTC())
		if !errors.Is(err, store.ErrConflict) || try == 3 {
			return err
		}
	}
}

// saveAuths is saveAuth for all of list, so that a node that dies takes little
// with it.
func (s *Server) saveAuths(ctx context.Context, list []store.Sandbox) {
	for _, sb := range list {
		if sb.AgentAuth == "" || ctx.Err() != nil {
			continue
		}
		if nc, err := s.resolveNode(ctx, sb.NodeID); err == nil {
			s.saveAuth(ctx, nc, sb)
		}
	}
}

// saveAuthsSoon runs saveAuths beside the reaper, one at a time: a guest that
// doesn't answer must not keep expired sandboxes alive.
func (s *Server) saveAuthsSoon(ctx context.Context, list []store.Sandbox) {
	if !s.savingAuth.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.savingAuth.Store(false)
		s.saveAuths(ctx, list)
	}()
}

// ---- the API ----

// authOwner is the owner whose logins the request is about.
func (s *Server) authOwner(r *http.Request) (caller, error) {
	c := callerOf(r)
	if c.policy != nil || c.sandboxID != "" {
		return c, errAuthNeedsFullKey
	}
	return c, nil
}

func (s *Server) handleListAuthProfiles(w http.ResponseWriter, r *http.Request) {
	out, err := s.listAuthProfiles(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) listAuthProfiles(r *http.Request) ([]proto.AuthProfile, error) {
	c, err := s.authOwner(r)
	if err != nil {
		return nil, err
	}
	profiles, err := s.cfg.Store.ListAuthProfiles(r.Context(), c.owner)
	if err != nil {
		return nil, err
	}
	sandboxes, err := s.listSandboxes(r.Context(), c)
	if err != nil {
		return nil, err
	}
	out := make([]proto.AuthProfile, 0, len(profiles))
	for _, p := range profiles {
		a, _ := authbundle.Get(p.Agent)
		v := proto.AuthProfile{Agent: p.Agent, Exclusive: a.Exclusive, Sandboxes: []string{}, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt}
		for _, sb := range sandboxes {
			if sb.State != proto.StateLost && slices.ContainsFunc(sandboxAuths(sb), func(x sandboxAuth) bool { return x.agent == p.Agent && x.gen != "" }) {
				v.Sandboxes = append(v.Sandboxes, sb.ID)
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// agentOf is the agent in the path.
func agentOf(r *http.Request) (string, error) {
	name := r.PathValue("agent")
	if err := authbundle.CheckNames([]string{name}); err != nil {
		return "", &apiError{code: http.StatusNotFound, msg: err.Error()}
	}
	return name, nil
}

// handleAuthLogin starts the sandbox a login happens in: the agent's official
// client, which reaches only its vendor.
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), createTimeout)
	defer cancel()
	c, err := s.authOwner(r)
	var agent string
	if err == nil {
		agent, err = agentOf(r)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	sb, err := s.createWith(ctx, c, proto.CreateSandboxRequest{
		Template:   codingAgentTemplate.ID,
		TimeoutSec: loginTimeoutSec,
		Egress:     &proto.EgressPolicy{},
		// Nothing but the login is meant to be served from it.
		PreviewAuth: "token",
		Metadata:    map[string]string{"safepit-agent-login": agent},
	}, []sandboxAuth{{agent: agent}}, nil, nil, nil)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, callerOf(r).show(sb))
}

// handleAuthCommit keeps the session made in a login sandbox.
func (s *Server) handleAuthCommit(w http.ResponseWriter, r *http.Request) {
	if err := s.commitAuth(r); err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) commitAuth(r *http.Request) error {
	c, err := s.authOwner(r)
	if err != nil {
		return err
	}
	agent, err := agentOf(r)
	if err != nil {
		return err
	}
	var req proto.AuthCommitRequest
	if err := decodeBody(r, &req); err != nil {
		return err
	}
	sb, nc, err := s.findSandbox(r.Context(), c, req.SandboxID)
	if err != nil {
		return err
	}
	if !slices.Contains(sandboxAuths(sb), sandboxAuth{agent: agent}) {
		return &apiError{code: http.StatusConflict, msg: "sandbox " + sb.ID + " was not made to log in to " + agent}
	}
	b, err := s.readAuth(r.Context(), nc, sb, agent)
	if err != nil {
		return err
	}
	if len(b.Files) == 0 {
		return &apiError{code: http.StatusConflict, msg: agent + " is not logged in there yet"}
	}
	return s.putAuth(r.Context(), c.owner, b)
}

func (s *Server) putAuth(ctx context.Context, owner string, b proto.AuthBundle) error {
	blob, err := s.sealAuth(authProfile{Owner: owner, Gen: newID("g"), Bundle: b})
	if err != nil {
		return err
	}
	return s.cfg.Store.PutAuthProfile(ctx, store.AuthProfile{OwnerID: owner, Agent: b.Agent, Blob: blob})
}

// handlePutAuthProfile keeps a token the vendor made for use without a browser
// (claude setup-token).
func (s *Server) handlePutAuthProfile(w http.ResponseWriter, r *http.Request) {
	if err := s.putSetupToken(r); err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) putSetupToken(r *http.Request) error {
	c, err := s.authOwner(r)
	if err != nil {
		return err
	}
	agent, err := agentOf(r)
	if err != nil {
		return err
	}
	if agent != "claude" {
		return &apiError{code: http.StatusBadRequest, msg: "only claude has setup tokens; run: sp agent login " + agent}
	}
	var req proto.AuthTokenRequest
	if err := decodeBody(r, &req); err != nil {
		return err
	}
	switch tok := req.SetupToken; {
	case tok == "" || len(tok) > maxSetupToken || strings.ContainsFunc(tok, func(r rune) bool { return r <= ' ' || r > '~' }):
		return &apiError{code: http.StatusBadRequest, msg: "setup_token must be what `claude setup-token` printed, on one line"}
	case strings.HasPrefix(tok, "sk-ant-api"):
		return &apiError{code: http.StatusBadRequest, msg: "this is an API key, not a setup token; use: sp secret set anthropic --provider anthropic"}
	}
	return s.putAuth(r.Context(), c.owner, proto.AuthBundle{Agent: agent, Files: map[string]proto.AuthFile{
		authbundle.SetupTokenFile: {Data: []byte(req.SetupToken), ModTime: time.Now().UTC()},
	}})
}

// handleDeleteAuthProfile forgets a login, here and in the sandboxes that have
// it.
func (s *Server) handleDeleteAuthProfile(w http.ResponseWriter, r *http.Request) {
	out, err := s.deleteAuthProfile(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) deleteAuthProfile(r *http.Request) (*proto.AuthLogout, error) {
	c, err := s.authOwner(r)
	if err != nil {
		return nil, err
	}
	agent, err := agentOf(r)
	if err != nil {
		return nil, err
	}
	// Before the login goes: without the list nobody would know where its session
	// still is, and a second logout would find no login.
	list, err := s.listSandboxes(r.Context(), c)
	if err != nil {
		return nil, err
	}
	switch err := s.cfg.Store.DeleteAuthProfile(r.Context(), c.owner, agent, r.URL.Query().Get("force") == "true"); {
	case errors.Is(err, store.ErrNotFound):
		return nil, &apiError{code: http.StatusNotFound, msg: "no login for " + agent}
	case errors.Is(err, store.ErrConflict):
		return nil, &apiError{code: http.StatusConflict, msg: "a sandbox is using the login for " + agent + "; delete it first, or use --force (?force=true) to log it out too"}
	case err != nil:
		return nil, err
	}
	// The login is gone: what is left is done even if the client leaves.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), deleteTimeout)
	defer cancel()
	// Again, for a sandbox made in between.
	if now, err := s.listSandboxes(ctx, c); err != nil {
		s.log.WarnContext(ctx, "a logout may have missed a sandbox made during it", "agent", agent, "err", err)
	} else {
		list = now
	}
	out := &proto.AuthLogout{Wiped: []string{}, Failed: []string{}}
	for _, sb := range list {
		if sb.State == proto.StateLost || !slices.Contains(authAgents(sb), agent) {
			continue
		}
		if err := s.wipeAuth(ctx, sb, agent); err != nil {
			s.log.WarnContext(ctx, "a sandbox still has the session of a deleted login", "sandbox", sb.ID, "agent", agent, "err", err)
			out.Failed = append(out.Failed, sb.ID)
			continue
		}
		out.Wiped = append(out.Wiped, sb.ID)
	}
	return out, nil
}

func (s *Server) wipeAuth(ctx context.Context, sb store.Sandbox, agent string) error {
	nc, err := s.resolveNode(ctx, sb.NodeID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, authCallTimeout)
	defer cancel()
	return nc.do(ctx, http.MethodDelete, authPath(sb, agent), nil, nil)
}

// checkTookAuth refuses a node that doesn't know agent_auth and left it out.
func checkTookAuth(sb store.Sandbox, ns proto.NodeSandbox) error {
	for _, agent := range authAgents(sb) {
		if !slices.Contains(ns.AgentAuth, agent) {
			return &apiError{code: http.StatusConflict, msg: "node " + sb.NodeID + " is too old for agent_auth; update it"}
		}
	}
	return nil
}

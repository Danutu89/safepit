package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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

// ---- the policy of an API key ----

// EncodeKeyPolicy returns p as the store keeps it, or an error that says what
// is wrong with it. nil gives "": a key without a policy.
func EncodeKeyPolicy(p *proto.KeyPolicy) (string, error) {
	if p == nil {
		return "", nil
	}
	if err := checkKeyPolicy(p); err != nil {
		return "", err
	}
	b, err := json.Marshal(p)
	return string(b), err
}

// ParseKeyPolicy reads what EncodeKeyPolicy returned. A limit this version
// doesn't know is an error: ignoring it would lift it.
func ParseKeyPolicy(stored string) (*proto.KeyPolicy, error) {
	if stored == "" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(stored)))
	dec.DisallowUnknownFields()
	var p *proto.KeyPolicy
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("key policy: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("key policy: data after it")
	}
	if p == nil {
		return nil, errors.New("key policy: null")
	}
	return p, checkKeyPolicy(p)
}

func checkKeyPolicy(p *proto.KeyPolicy) error {
	for _, n := range []struct {
		name string
		v    int
		max  int
	}{
		{"max_concurrent", p.MaxConcurrent, 1 << 30},
		{"idle_pause_sec", p.IdlePauseSec, maxTimeoutSec},
		{"idle_delete_sec", p.IdleDeleteSec, maxTimeoutSec},
		{"max_ttl_sec", p.MaxTTLSec, maxTimeoutSec},
	} {
		if n.v < 0 || n.v > n.max {
			return fmt.Errorf("key policy: %s must be between 0 and %d", n.name, n.max)
		}
	}
	if p.IdleDeleteSec > 0 && p.IdlePauseSec > p.IdleDeleteSec {
		return errors.New("key policy: idle_pause_sec can't be over idle_delete_sec")
	}
	for i, name := range p.Secrets {
		if err := checkSecretName(name); err != nil {
			return fmt.Errorf("key policy: %w", err)
		}
		if slices.Contains(p.Secrets[:i], name) {
			return fmt.Errorf("key policy: secret %q is there twice", name)
		}
	}
	for i, account := range p.AgentAccounts {
		agent, name, ok := strings.Cut(account, "=")
		if !ok || !slices.Contains(authbundle.AccountAgents(), agent) || checkSecretName(name) != nil {
			return fmt.Errorf("key policy: agent_accounts: %q must be agent=name, with one of the agents %s", account, strings.Join(authbundle.AccountAgents(), ", "))
		}
		if slices.Contains(p.AgentAccounts[:i], account) {
			return fmt.Errorf("key policy: account %q is there twice", account)
		}
	}
	if p.Egress == nil {
		return nil
	}
	if len(p.Egress.Credentials) > 0 {
		return errors.New("key policy: it can't hold credentials, only the names of secrets")
	}
	if err := egress.CheckPolicy(p.Egress); err != nil {
		return fmt.Errorf("key policy: %w", err)
	}
	return nil
}

// ---- what a caller may give a sandbox ----

// expiry is when a sandbox that c makes now expires, for the timeout_sec it
// asked for; nil = never.
func (c caller) expiry(timeoutSec int, now time.Time) (*time.Time, error) {
	if c.policy != nil && c.policy.MaxTTLSec > 0 {
		if timeoutSec > c.policy.MaxTTLSec {
			return nil, &apiError{code: http.StatusForbidden, msg: fmt.Sprintf("timeout_sec is over the %d seconds this API key allows", c.policy.MaxTTLSec)}
		}
		if timeoutSec == 0 {
			timeoutSec = c.policy.MaxTTLSec
		}
	}
	if timeoutSec == 0 {
		return nil, nil
	}
	t := now.UTC().Add(time.Duration(timeoutSec) * time.Second)
	return &t, nil
}

// laterExpiry is when sb expires after c asked for timeoutSec from now. A key
// with a longest time counts it from when the sandbox was made: asking again
// gains nothing.
func (c caller) laterExpiry(sb store.Sandbox, timeoutSec int, now time.Time) (*time.Time, error) {
	var at *time.Time
	if timeoutSec > 0 {
		t := now.UTC().Add(time.Duration(timeoutSec) * time.Second)
		at = &t
	}
	if c.policy != nil && c.policy.MaxTTLSec > 0 {
		if most := sb.CreatedAt.Add(time.Duration(c.policy.MaxTTLSec) * time.Second); at == nil || at.After(most) {
			return nil, &apiError{code: http.StatusForbidden, msg: fmt.Sprintf("this API key keeps a sandbox for at most %d seconds, so this one until %s", c.policy.MaxTTLSec, most.UTC().Format(time.RFC3339))}
		}
	}
	return at, nil
}

func checkTimeout(sec int, never string) error {
	if sec < 0 {
		return &apiError{code: http.StatusBadRequest, msg: "timeout_sec must be >= 0"}
	}
	if sec > maxTimeoutSec {
		return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("timeout_sec must be at most %d (10 years); %s for no expiry", maxTimeoutSec, never)}
	}
	return nil
}

// forkExpiry is when a copy of sb that c makes now expires: with its source, or
// sooner if the key of c says so.
func (c caller) forkExpiry(sb store.Sandbox, now time.Time) *time.Time {
	most, _ := c.expiry(0, now)
	if most == nil || sb.ExpiresAt != nil && sb.ExpiresAt.Before(*most) {
		return sb.ExpiresAt
	}
	return most
}

// idle returns the limits c gives a new sandbox.
func (c caller) idle() proto.IdleLimits {
	if c.policy == nil {
		return proto.IdleLimits{}
	}
	return proto.IdleLimits{IdlePauseSec: c.policy.IdlePauseSec, IdleDeleteSec: c.policy.IdleDeleteSec}
}

func idleLimits(sb store.Sandbox) proto.IdleLimits {
	return proto.IdleLimits{IdlePauseSec: sb.IdlePauseSec, IdleDeleteSec: sb.IdleDeleteSec}
}

// ceiling is the most a sandbox made by c may reach. Only for a key with a
// policy.
func (s *Server) ceiling(ctx context.Context, c caller) (*proto.EgressPolicy, error) {
	p := &proto.EgressPolicy{}
	switch {
	case c.policy.Egress != nil:
		p = c.policy.Egress
	case s.cfg.DefaultEgress != nil:
		p = s.cfg.DefaultEgress
	}
	creds, err := s.secrets(ctx, c.owner, c.policy.Secrets)
	if err != nil || len(creds) == 0 {
		return p, err
	}
	q := *p
	q.Credentials = slices.Concat(p.Credentials, slices.Concat(creds...))
	return &q, nil
}

// narrowed returns p when it asks for nothing outside ceiling. A request that
// says nothing of private addresses gets them blocked when the ceiling does.
func narrowed(ceiling, p *proto.EgressPolicy, whose string) (*proto.EgressPolicy, error) {
	if err := egress.CheckPolicy(p); err != nil {
		return nil, &apiError{code: http.StatusBadRequest, msg: "egress: " + err.Error()}
	}
	if p.BlockPrivate == nil && ceiling.BlockPrivate != nil && *ceiling.BlockPrivate {
		q := *p
		q.BlockPrivate = ceiling.BlockPrivate
		p = &q
	}
	if err := egress.Covers(ceiling, p); err != nil {
		return nil, &apiError{code: http.StatusForbidden, msg: "egress wider than " + whose + ": " + err.Error()}
	}
	return p, nil
}

// egressFor is the policy of a sandbox c makes, asking for req (nil = nothing
// asked). nil = the node's default, deny all.
func (s *Server) egressFor(ctx context.Context, c caller, req *proto.EgressPolicy) (*proto.EgressPolicy, error) {
	if req != nil {
		creds, err := s.named(ctx, c, req.Credentials)
		if err != nil {
			return nil, err
		}
		q := *req
		q.Credentials = creds
		req = &q
	}
	if c.policy == nil {
		if req == nil {
			req = s.cfg.DefaultEgress
		}
		return req, nil
	}
	ceiling, err := s.ceiling(ctx, c)
	if err != nil {
		return nil, err
	}
	if req == nil {
		return ceiling, checkClashes(ceiling.Credentials)
	}
	return narrowed(ceiling, req, "this API key allows")
}

// forkEgress is the policy of a copy of sb made by c, nil when the record of sb
// doesn't know it. A key can't copy a sandbox that has more than the key
// allows now: the policy may have been widened from outside, or the key's
// narrowed since. Its secrets are those of now.
func (s *Server) forkEgress(ctx context.Context, c caller, sb store.Sandbox) (*proto.EgressPolicy, error) {
	p, err := s.policyNow(ctx, sb)
	if err != nil || c.policy == nil {
		return p, err
	}
	if p == nil {
		return nil, errPolicyUnknown(http.StatusForbidden)
	}
	ceiling, err := s.ceiling(ctx, c)
	if err != nil {
		return nil, err
	}
	accounts, err := s.keyAccounts(ctx, c)
	if err != nil {
		return nil, err
	}
	ceiling = withAccounts(ceiling, accounts)
	p = renewed(ceiling, p)
	if err := egress.Covers(ceiling, p); err != nil {
		return nil, &apiError{code: http.StatusForbidden, msg: "the sandbox has more egress than this API key allows: " + err.Error()}
	}
	return p, nil
}

func errPolicyUnknown(code int) error {
	return &apiError{code: code, msg: "the egress policy of this sandbox is not on record (it is older than this server); set it whole with PUT, using an API key without a policy"}
}

// ---- the policy of a sandbox in the store ----

// policyKeyLabel keeps this key apart from the others made from the same
// secret.
const policyKeyLabel = "sp egress policy encryption v1"

func derivedKey(secret, label string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(label))
	return hex.EncodeToString(mac.Sum(nil))
}

// sealPolicy returns p as the store keeps it, with the credential values
// encrypted. nil is stored as the empty policy it means: "" would say that
// nobody knows.
func (s *Server) sealPolicy(p *proto.EgressPolicy) (string, error) {
	if p == nil {
		p = &proto.EgressPolicy{}
	}
	q := *p
	q.Credentials = slices.Clone(p.Credentials)
	for i := range q.Credentials {
		v, err := cluster.Encrypt(s.policyKey, q.Credentials[i].Value)
		if err != nil {
			return "", fmt.Errorf("seal egress policy: %w", err)
		}
		q.Credentials[i].Value = v
	}
	b, err := json.Marshal(q)
	return string(b), err
}

// openPolicy returns the policy on the record of sb, nil when it isn't known:
// the sandbox is older than the record, or its credentials were encrypted with
// a key this server doesn't have.
func (s *Server) openPolicy(sb store.Sandbox) *proto.EgressPolicy {
	p := s.sealedPolicy(sb)
	if p == nil {
		return nil
	}
	for i := range p.Credentials {
		v, err := cluster.Decrypt(s.policyKey, p.Credentials[i].Value)
		if err != nil {
			s.log.Error("egress credentials of a sandbox can't be read; was the cluster secret changed?", "sandbox", sb.ID, "err", err)
			return nil
		}
		p.Credentials[i].Value = v
	}
	return p
}

// sealedPolicy is openPolicy with the credential values left encrypted.
func (s *Server) sealedPolicy(sb store.Sandbox) *proto.EgressPolicy {
	if sb.EgressPolicy == "" {
		return nil
	}
	p := &proto.EgressPolicy{}
	if err := json.Unmarshal([]byte(sb.EgressPolicy), p); err != nil {
		s.log.Error("egress policy of a sandbox can't be read", "sandbox", sb.ID, "err", err)
		return nil
	}
	return p
}

// egressInfo is p as c sees it: of the secrets it has the names of those that c
// may use.
func egressInfo(c caller, p *proto.EgressPolicy) proto.EgressInfo {
	info := proto.EgressInfo{
		AllowDomains: append([]string{}, p.AllowDomains...),
		Credentials:  []proto.CredentialInfo{},
		BlockPrivate: p.BlockPrivate,
		UpgradeHTTPS: p.UpgradeHTTPS,
		InterceptTLS: p.Intercepts(),
	}
	for _, cr := range p.Credentials {
		one := proto.CredentialInfo{Domain: cr.Domain, Header: cr.Header, AllowHTTP: cr.AllowHTTP, Gone: cr.Gone}
		if !ofAccount(cr) && (c.policy == nil || slices.Contains(c.policy.Secrets, cr.Secret)) {
			one.Secret = cr.Secret
		}
		info.Credentials = append(info.Credentials, one)
	}
	return info
}

// ---- live changes ----

const (
	// egressPushTimeout bounds the call that gives a node a new policy.
	egressPushTimeout = 30 * time.Second
	// egressLeaseTTL outlasts a change: two pushes and the writes around them.
	egressLeaseTTL = 3 * egressPushTimeout
	// egressLockWait is how long a change waits for another of the same
	// sandbox.
	egressLockWait = 10 * time.Second
)

// lockEgress lets one change of a sandbox's policy at a time through, on all
// replicas: otherwise the record could end up with one and the node with the
// other.
func (s *Server) lockEgress(ctx context.Context, id string) (func(), error) {
	unlock := s.egressLocks.lock(id)
	ls, ok := s.cfg.Store.(store.LeaseStore)
	if !ok {
		return unlock, nil
	}
	name, holder := "egress/"+id, newID("eg")
	for deadline := time.Now().Add(egressLockWait); ; {
		got, err := ls.AcquireLease(ctx, name, holder, egressLeaseTTL, time.Now())
		if err != nil {
			unlock()
			return nil, s.storeErr(err)
		}
		if got {
			return func() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageTimeout)
				defer cancel()
				if err := ls.ReleaseLease(ctx, name, holder); err != nil {
					s.log.WarnContext(ctx, "release egress lease", "sandbox", id, "err", err)
				}
				unlock()
			}, nil
		}
		if time.Now().After(deadline) {
			unlock()
			return nil, &apiError{code: http.StatusServiceUnavailable, msg: "another change of this sandbox's egress policy is under way, try again", retryAfter: 1}
		}
		select {
		case <-ctx.Done():
			unlock()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// changeEgress replaces the policy of a running sandbox of c with what change
// makes of the current one (nil = not known), and returns the new one. A key
// with a policy can only narrow it.
//
// The caller has read the whole request and checked that the sandbox is one of
// c's: nothing here waits for a client while others wait for the lock.
//
// The record is written before the node is told, and put back when the node
// did not take it: a sandbox never has more than its record says, except when
// neither the change nor its undoing got an answer.
func (s *Server) changeEgress(ctx context.Context, c caller, id string, change func(cur *proto.EgressPolicy) (*proto.EgressPolicy, error)) (*proto.EgressPolicy, error) {
	unlock, err := s.lockEgress(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.changeEgressLocked(ctx, c, id, change)
}

// changeEgressLocked is changeEgress for a caller that holds lockEgress(id).
func (s *Server) changeEgressLocked(ctx context.Context, c caller, id string, change func(cur *proto.EgressPolicy) (*proto.EgressPolicy, error)) (*proto.EgressPolicy, error) {
	return s.replaceEgress(ctx, c, id, func(cur *proto.EgressPolicy) (*proto.EgressPolicy, error) {
		next, err := change(cur)
		if err != nil {
			return nil, err
		}
		next = keepAccounts(cur, next)
		if err := checkAccountHosts(next.Credentials); err != nil {
			return nil, err
		}
		if c.policy == nil {
			return next, nil
		}
		if cur == nil {
			return nil, errPolicyUnknown(http.StatusForbidden)
		}
		return narrowed(cur, next, "the sandbox has now, and this API key can only narrow it")
	})
}

// replaceEgress is changeEgressLocked for a change that c may make.
func (s *Server) replaceEgress(ctx context.Context, c caller, id string, change func(cur *proto.EgressPolicy) (*proto.EgressPolicy, error)) (*proto.EgressPolicy, error) {
	sb, nc, err := s.findForEgress(ctx, c, id) // as the change before this one left it
	if err != nil {
		return nil, err
	}
	cur, err := s.policyNow(ctx, sb)
	if err != nil {
		return nil, err
	}
	next, err := change(cur)
	if err != nil {
		return nil, err
	}
	if err := checkAuthEgress(next, sandboxAuths(sb)); err != nil {
		return nil, err
	}
	sealed, err := s.sealPolicy(next)
	if err != nil {
		return nil, err
	}

	ctx = context.WithoutCancel(ctx) // a client that leaves doesn't stop it halfway
	// Until the node has it, rollOut is to give it the policy on record, should
	// this end halfway.
	if err := s.cfg.Store.SetSandboxEgress(ctx, sb.ID, sealed, notKnown(next)...); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &apiError{code: http.StatusNotFound, msg: "sandbox not found"}
		}
		return nil, s.storeErr(err)
	}
	failed := s.pushEgress(ctx, nc, sb.ID, next)
	if failed == nil {
		uses, err := s.usesOf(ctx, sb.OwnerID, next)
		if err == nil && uses != nil {
			err = s.setEgress(ctx, sb.ID, sealed, uses)
		}
		if err != nil {
			s.log.WarnContext(ctx, "the secrets of a sandbox are not on record, and will be sent again", "sandbox", sb.ID, "err", err)
		}
		return next, nil
	}
	if err := s.cfg.Store.SetSandboxEgress(ctx, sb.ID, sb.EgressPolicy, notKnown(cur)...); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.ErrorContext(ctx, "egress policy on record is not the one on the node", "sandbox", sb.ID, "err", err)
	}
	if !nodeDidNothing(failed) && cur != nil {
		if err := s.pushEgress(ctx, nc, sb.ID, cur); err != nil && !nodeDidNothing(err) {
			s.log.ErrorContext(ctx, "node may have an egress policy that was refused to the client", "sandbox", sb.ID, "node", sb.NodeID, "err", err)
		}
	}
	return nil, failed
}

// nodeDidNothing reports whether err, from a call to a node, means that the
// node refused it or was never reached. Otherwise it may have done it.
func nodeDidNothing(err error) bool {
	var ae *apiError
	var op *net.OpError
	return errors.As(err, &ae) && ae.code < http.StatusBadGateway ||
		errors.Is(err, errNoTunnel) || errors.Is(err, errNodeRefused) || isNodeFull(err) ||
		errors.As(err, &op) && op.Op == "dial"
}

func (s *Server) handleGetEgress(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	sb, err := s.ownSandbox(r.Context(), c, r.PathValue("id"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	p := s.sealedPolicy(sb)
	if p == nil {
		s.writeErr(w, r, errPolicyUnknown(http.StatusConflict))
		return
	}
	writeJSON(w, http.StatusOK, egressInfo(c, p))
}

func (s *Server) handlePutEgress(w http.ResponseWriter, r *http.Request) {
	p := &proto.EgressPolicy{}
	_, err := s.egressRequest(r, p, func(*proto.EgressPolicy) (_ *proto.EgressPolicy, err error) {
		p.Credentials, err = s.named(r.Context(), callerOf(r), p.Credentials)
		return p, err
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePatchEgress(w http.ResponseWriter, r *http.Request) {
	var patch proto.EgressPatch
	p, err := s.egressRequest(r, &patch, func(cur *proto.EgressPolicy) (*proto.EgressPolicy, error) {
		if patch == (proto.EgressPatch{}) {
			return nil, &apiError{code: http.StatusBadRequest, msg: "nothing to change: send at least one of allow_domains, credentials, block_private, upgrade_https, intercept_tls"}
		}
		if cur == nil {
			return nil, errPolicyUnknown(http.StatusConflict)
		}
		if patch.Credentials != nil {
			creds, err := s.named(r.Context(), callerOf(r), *patch.Credentials)
			if err != nil {
				return nil, err
			}
			patch.Credentials = &creds
		}
		return patched(cur, patch), nil
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, egressInfo(callerOf(r), p))
}

// egressRequest reads the request into body and then does changeEgress.
func (s *Server) egressRequest(r *http.Request, body any, change func(cur *proto.EgressPolicy) (*proto.EgressPolicy, error)) (*proto.EgressPolicy, error) {
	c, id := callerOf(r), r.PathValue("id")
	if _, _, err := s.findForEgress(r.Context(), c, id); err != nil {
		return nil, err
	}
	if err := decodeBody(r, body); err != nil {
		return nil, err
	}
	return s.changeEgress(r.Context(), c, id, change)
}

func patched(cur *proto.EgressPolicy, patch proto.EgressPatch) *proto.EgressPolicy {
	p := *cur
	if patch.AllowDomains != nil {
		p.AllowDomains = *patch.AllowDomains
	}
	if patch.Credentials != nil {
		p.Credentials = *patch.Credentials
	}
	if patch.BlockPrivate != nil {
		p.BlockPrivate = patch.BlockPrivate
	}
	if patch.UpgradeHTTPS != nil {
		p.UpgradeHTTPS = *patch.UpgradeHTTPS
	}
	if patch.InterceptTLS != nil {
		p.InterceptTLS = *patch.InterceptTLS
	}
	return &p
}

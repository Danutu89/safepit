package gateway

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// New values of named secrets on their way into the sandboxes that use them.
//
// A credential on the record of a sandbox says which secret it is from
// (Credential.Secret), and the store which version of each secret the node of
// the sandbox has (store.SecretUse). Whatever writes or deletes a secret marks
// the sandboxes that use it as behind. A loop, or a request that needs such a
// sandbox sooner, builds its policy again and gives it to the node, which takes
// it without waking the sandbox.

const (
	// matchEvery is how often sandboxes from before are matched with secrets,
	// and the uses on record compared with what the secrets are.
	matchEvery = time.Minute
	// rolloutNames is how many sandboxes of each kind a rollout names.
	rolloutNames = 100
)

// goneValue is what a node too old for Credential.Gone sends in the place of a
// deleted secret.
const goneValue = "deleted"

// forNode is p as a node gets it: whose value a credential is, is of no use
// there.
func forNode(p *proto.EgressPolicy) *proto.EgressPolicy {
	if p == nil || !slices.ContainsFunc(p.Credentials, func(c proto.Credential) bool { return c.Secret != "" }) {
		return p
	}
	q := *p
	q.Credentials = slices.Clone(p.Credentials)
	for i := range q.Credentials {
		q.Credentials[i].Secret = ""
	}
	return &q
}

// secretNames are the secrets that p has, in order.
func secretNames(p *proto.EgressPolicy) []string {
	var out []string
	if p != nil {
		for _, c := range p.Credentials {
			if c.Secret != "" && !slices.Contains(out, c.Secret) {
				out = append(out, c.Secret)
			}
		}
	}
	return out
}

func credentialsOf(p *proto.EgressPolicy, name string) []proto.Credential {
	return slices.DeleteFunc(slices.Clone(p.Credentials), func(c proto.Credential) bool { return c.Secret != name })
}

// notKnown are the uses of p when it isn't sure that a node has it.
func notKnown(p *proto.EgressPolicy) []store.SecretUse {
	var out []store.SecretUse
	for _, name := range secretNames(p) {
		out = append(out, store.SecretUse{Name: name, Version: store.VersionUnknown})
	}
	return out
}

// usesOf are the secrets of owner in p, each with the version that p has the
// values of.
func (s *Server) usesOf(ctx context.Context, owner string, p *proto.EgressPolicy) ([]store.SecretUse, error) {
	uses := notKnown(p)
	if len(uses) == 0 {
		return nil, nil
	}
	all, err := s.secretsFor(ctx, owner, secretNames(p))
	if err != nil {
		return nil, s.storeErr(err)
	}
	for i, u := range uses {
		has := credentialsOf(p, u.Name)
		sec, ok := secretIn(all, owner, u.Name)
		if !ok {
			if !slices.ContainsFunc(has, func(c proto.Credential) bool { return !c.Gone }) {
				uses[i].Version = 0
			}
			continue
		}
		if now, err := s.credentials(sec); err == nil && slices.EqualFunc(has, now, sameCredential) {
			uses[i].Version, uses[i].WrittenAt = sec.Version, sec.UpdatedAt
		}
	}
	return uses, nil
}

func sameCredential(a, b proto.Credential) bool {
	return a.Domain == b.Domain && a.Header == b.Header && a.Value == b.Value && a.OnlySent == b.OnlySent && a.Gone == b.Gone && a.Allow == b.Allow && a.Shown == b.Shown
}

func secretIn(all []store.Secret, owner, name string) (store.Secret, bool) {
	i := slices.IndexFunc(all, func(sec store.Secret) bool { return sec.OwnerID == owner && sec.Name == name })
	if i < 0 {
		return store.Secret{}, false
	}
	return all[i], true
}

// refreshed is the policy p of a sandbox of owner with its secrets as they are
// now, and their uses. A secret that can't go in, because it can't be read or
// goes to the same place as another credential, stays as it was, and its use
// says why. One that was deleted leaves its places behind: requests to them are
// refused.
func (s *Server) refreshed(ctx context.Context, owner string, auths []sandboxAuth, p *proto.EgressPolicy) (*proto.EgressPolicy, []store.SecretUse, error) {
	names := secretNames(p)
	if len(names) == 0 {
		return p, nil, nil
	}
	all, err := s.secretsFor(ctx, owner, names)
	if err != nil {
		return nil, nil, s.storeErr(err)
	}
	uses := make([]store.SecretUse, len(names))
	fresh := map[string][]proto.Credential{}
	for i, name := range names {
		uses[i].Name = name
		old := credentialsOf(p, name)
		sec, ok := secretIn(all, owner, name)
		if !ok {
			for j := range old {
				old[j].Value, old[j].Env, old[j].Files, old[j].OnlySent, old[j].Gone = goneValue, nil, nil, false, true
			}
			fresh[name] = old
			continue
		}
		uses[i].Version, uses[i].WrittenAt = sec.Version, sec.UpdatedAt
		creds, err := s.credentials(sec)
		if err != nil {
			s.log.ErrorContext(ctx, "a secret can't be read; was the cluster secret changed?", "owner", owner, "secret", name, "err", err)
			uses[i].Error = "the secret can't be read; store it again"
			continue
		}
		for j := range creds {
			creds[j].AllowHTTP = slices.ContainsFunc(old, func(c proto.Credential) bool { return c.AllowHTTP })
		}
		fresh[name] = creds
	}
	fits := func(p *proto.EgressPolicy) error {
		return cmp.Or(checkClashes(p.Credentials), checkAuthEgress(p, auths))
	}
	if q := withSecrets(p, fresh); fits(q) == nil {
		return q, uses, nil
	}
	// Those that fit, one after the other.
	for i, name := range names {
		creds, ok := fresh[name]
		if !ok {
			continue
		}
		q := withSecrets(p, map[string][]proto.Credential{name: creds})
		if err := fits(q); err != nil {
			uses[i].Error = err.Error() // it names places, not values
			continue
		}
		p = q
	}
	return p, uses, nil
}

// withSecrets is p with the credentials of some secrets replaced, each where
// its first one was.
func withSecrets(p *proto.EgressPolicy, fresh map[string][]proto.Credential) *proto.EgressPolicy {
	q := *p
	q.Credentials = nil
	done := map[string]bool{}
	for _, c := range p.Credentials {
		creds, ok := fresh[c.Secret]
		if c.Secret == "" || !ok {
			q.Credentials = append(q.Credentials, c)
		} else if !done[c.Secret] {
			done[c.Secret] = true
			q.Credentials = append(q.Credentials, creds...)
		}
	}
	return &q
}

// ---- the loop ----

// rollOut gives the sandboxes that are behind what their secrets are now. A
// node that is still at an earlier round is left to finish it.
func (s *Server) rollOut(ctx context.Context) {
	list, err := s.cfg.Store.ListSecretState(ctx, store.SecretsBehind)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "sandboxes that need new secrets can't be listed", "err", err)
		}
		return
	}
	byNode := map[string][]store.Sandbox{}
	for _, sb := range list {
		byNode[sb.NodeID] = append(byNode[sb.NodeID], sb)
	}
	for id, list := range byNode {
		if _, busy := s.rolling.LoadOrStore(id, true); busy {
			continue
		}
		go func() {
			defer s.rolling.Delete(id)
			nc, err := s.resolveNode(ctx, id)
			if err != nil {
				return // when it is back
			}
			slots := make(chan struct{}, settleParallel)
			var wg sync.WaitGroup
			for _, sb := range list {
				slots <- struct{}{}
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-slots }()
					s.rollOne(ctx, nc, sb.ID)
				}()
			}
			wg.Wait()
		}()
	}
}

// rollOne gives one sandbox, whose node is nc, what its secrets are now. What
// fails is tried again in the next round.
func (s *Server) rollOne(ctx context.Context, nc *nodeConn, id string) {
	ctx, cancel := context.WithTimeout(ctx, egressLockWait+egressPushTimeout)
	defer cancel()
	unlock, err := s.lockEgress(ctx, id)
	if err == nil {
		defer unlock()
		err = s.rollLocked(ctx, nc, id)
	}
	if err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "a sandbox didn't get the new value of a secret, will retry", "sandbox", id, "node", nc.id, "err", err)
	}
}

func (s *Server) rollLocked(ctx context.Context, nc *nodeConn, id string) error {
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if sb.SecretState != store.SecretsBehind || sb.NodeID != nc.id || sb.State == proto.StateCreating || sb.State == proto.StateLost {
		return nil
	}
	cur := s.openPolicy(sb)
	if cur == nil {
		// Its values are lost to this server, so it can't send the others along.
		return s.setUses(ctx, sb, sb.EgressPolicy, "the egress policy of the sandbox can't be read; set it again with PUT")
	}
	next, uses, err := s.refreshed(ctx, sb.OwnerID, sandboxAuths(sb), cur)
	if err != nil {
		return err
	}
	sealed, err := s.sealPolicy(next)
	if err != nil {
		return err
	}
	// The node first: until the record says that it has them, it is asked again.
	err = s.pushEgress(ctx, nc, id, next)
	var ae *apiError
	switch {
	case errors.As(err, &ae) && (ae.code == http.StatusNotFound || ae.code == http.StatusGone):
		return nil // the node lost it, which it tells by itself
	case errors.As(err, &ae) && ae.code == http.StatusBadRequest:
		return s.setUses(ctx, sb, sb.EgressPolicy, "its node refused it")
	case err != nil:
		return err
	}
	return s.setEgress(ctx, id, sealed, uses)
}

func (s *Server) pushEgress(ctx context.Context, nc *nodeConn, id string, p *proto.EgressPolicy) error {
	ctx, cancel := context.WithTimeout(ctx, egressPushTimeout)
	defer cancel()
	return nc.do(ctx, http.MethodPut, "/internal/v1/sandboxes/"+id+"/egress", forNode(p), nil)
}

func (s *Server) setEgress(ctx context.Context, id, sealed string, uses []store.SecretUse) error {
	err := s.cfg.Store.SetSandboxEgress(ctx, id, sealed, uses...)
	if errors.Is(err, store.ErrNotFound) {
		return nil // deleted meanwhile
	}
	return err
}

// setUses notes that sb can't have its secrets as they are now.
func (s *Server) setUses(ctx context.Context, sb store.Sandbox, sealed, why string) error {
	names := secretNames(s.sealedPolicy(sb))
	all, err := s.secretsFor(ctx, sb.OwnerID, names)
	if err != nil {
		return err
	}
	var uses []store.SecretUse
	for _, name := range names {
		sec, _ := secretIn(all, sb.OwnerID, name)
		uses = append(uses, store.SecretUse{Name: name, Version: sec.Version, WrittenAt: sec.UpdatedAt, Error: why})
	}
	return s.setEgress(ctx, sb.ID, sealed, uses)
}

// current gives sb its secrets as they are now, for a request that may wake it.
// The request goes on whatever comes of it, to the node's own answer.
func (s *Server) current(ctx context.Context, nc *nodeConn, sb store.Sandbox) {
	if sb.SecretState == store.SecretsBehind && sb.State != proto.StateCreating {
		s.rollOne(context.WithoutCancel(ctx), nc, sb.ID)
	}
}

// ---- sandboxes from before ----

// matchSecrets finds which secrets the sandboxes use that were made before that
// was kept: of all owners, or of one.
func (s *Server) matchSecrets(ctx context.Context, owner string) error {
	list, err := s.cfg.Store.ListSecretState(ctx, store.SecretsUnmatched)
	if err != nil {
		return s.storeErr(err)
	}
	for _, sb := range list {
		if owner == "" || sb.OwnerID == owner {
			if err := s.matchOne(ctx, sb.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) matchOne(ctx context.Context, id string) error {
	unlock, err := s.lockEgress(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && sb.SecretState != store.SecretsUnmatched {
		return nil
	}
	if err != nil {
		return err
	}
	p, err := s.tagged(ctx, sb)
	if err != nil {
		return err
	}
	if p == nil {
		return s.setEgress(ctx, id, sb.EgressPolicy, nil)
	}
	sealed, err := s.sealPolicy(p)
	if err != nil {
		return err
	}
	uses, err := s.usesOf(ctx, sb.OwnerID, p)
	if err != nil {
		return err
	}
	return s.setEgress(ctx, id, sealed, uses)
}

// tagged is the policy on the record of sb, nil when it isn't known. That of a
// sandbox from before gets the names of the secrets in it.
func (s *Server) tagged(ctx context.Context, sb store.Sandbox) (*proto.EgressPolicy, error) {
	p := s.openPolicy(sb)
	if p == nil || len(p.Credentials) == 0 || sb.SecretState != store.SecretsUnmatched {
		return p, nil
	}
	all, err := s.cfg.Store.ListSecrets(ctx, sb.OwnerID)
	if err != nil {
		return nil, s.storeErr(err)
	}
	for _, sec := range all {
		if creds, err := s.credentials(sec); err == nil {
			tagSecret(p, sec.Name, creds)
		}
	}
	return p, nil
}

// policyNow is the policy of sb with its secrets as they are now, nil when it
// isn't known.
func (s *Server) policyNow(ctx context.Context, sb store.Sandbox) (*proto.EgressPolicy, error) {
	p, err := s.tagged(ctx, sb)
	if err == nil {
		p, _, err = s.refreshed(ctx, sb.OwnerID, sandboxAuths(sb), p)
	}
	return p, err
}

// tagSecret says of the credentials in p that they are those of a secret, if it
// has all of them.
func tagSecret(p *proto.EgressPolicy, name string, creds []proto.Credential) {
	var at []int
	for _, c := range creds {
		i := slices.IndexFunc(p.Credentials, func(o proto.Credential) bool {
			return o.Secret == "" && o.Domain == c.Domain && o.Header == c.Header && o.Value == c.Value
		})
		if i < 0 {
			return
		}
		at = append(at, i)
	}
	for _, i := range at {
		p.Credentials[i].Secret = name
	}
}

// matchLoop is the part of ownerLoop that isn't urgent.
func (s *Server) matchLoop(ctx context.Context) {
	if _, busy := s.rolling.LoadOrStore("", true); busy {
		return
	}
	go func() {
		defer s.rolling.Delete("")
		ctx, cancel := context.WithTimeout(ctx, 10*matchEvery)
		defer cancel()
		err := s.matchSecrets(ctx, "")
		if err == nil {
			err = s.cfg.Store.ReconcileSecretUses(ctx)
		}
		if err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "sandboxes can't be matched with secrets, will retry", "err", err)
		}
	}()
}

// ---- admin ----

// rollout is how far sec, which may be deleted, is on its way.
func (s *Server) rollout(ctx context.Context, sec store.Secret) (*proto.Rollout, error) {
	ro, err := s.cfg.Store.SecretRollout(ctx, sec.OwnerID, sec.Name, rolloutNames)
	if err != nil {
		return nil, s.storeErr(err)
	}
	out := &proto.Rollout{Version: sec.Version, Sandboxes: ro.Sandboxes, Applied: ro.Applied, Pending: append([]string{}, ro.Pending...), Failed: []proto.RolloutFailed{}}
	for _, f := range ro.Failed {
		out.Failed = append(out.Failed, proto.RolloutFailed{SandboxID: f.SandboxID, Error: f.Error})
	}
	return out, nil
}

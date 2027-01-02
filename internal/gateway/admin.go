package gateway

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

// The admin API: docs/ADMIN-API.md. It is on an address of its own and opens
// only with an admin token, which is looked up in another table than API keys.
// No code here takes an API key, and authed takes no admin token.

const (
	// AdminTokenPrefix begins an admin token, adminIDPrefix the id of one. The
	// id has no '.', which ends it in the tokens of links.
	AdminTokenPrefix = "spa_"
	adminIDPrefix    = "adm_"

	// adminTouch is how old the last use on record of a token may be.
	adminTouch = time.Minute
	// maxKeyName and maxSecretValue bound what an admin sends.
	maxKeyName     = 200
	maxSecretValue = 64 << 10
	// defaultJoinTTL is that of sp token create.
	defaultJoinTTL = 24 * time.Hour
)

// NewAdminToken makes the token of a new row, or of one that is rotated.
func NewAdminToken() (token, prefix string) {
	token = randomToken(AdminTokenPrefix)
	return token, token[:12]
}

// NewAdminID is the id of a new row.
func NewAdminID() string { return newID(adminIDPrefix) }

func isAdminID(id string) bool { return strings.HasPrefix(id, adminIDPrefix) }

// adminFeatures are the parts of the contract that work.
var adminFeatures = []string{"keys", "secrets", "rollout", "nodes", "join_tokens", "on_behalf", "limits", "suspension", "defaults", "usage", "events", "agent_accounts", "run", "sizes", "snapshot_events", "queue", "owner_guard", "disk_usage", "owner_nodes", "moves", "lost_nodes", "node_labels", "owner_pools", "own_limits", "node_versions", "node_sleep", "key_activity", "burst_vcpus"}

// ownerID is what a new owner may be called. An older one with another name is
// there already, see ownerIn.
var ownerID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)

func (s *Server) adminRoutes() {
	m := s.admin
	m.HandleFunc("GET /admin/v1", s.handleAdminInfo)
	m.HandleFunc("GET /admin/v1/openapi.json", s.handleAdminOpenAPI())

	s.ownerRoutes()                                                 // owners.go
	s.admin.HandleFunc("GET /admin/v1/usage", s.handleAdminUsage)   // usage.go
	s.admin.HandleFunc("GET /admin/v1/events", s.handleAdminEvents) // events.go

	m.HandleFunc("GET /admin/v1/owners/{owner}/keys", s.ofOwner(s.handleAdminKeys))
	m.HandleFunc("POST /admin/v1/owners/{owner}/keys", s.ofOwner(s.handleAdminCreateKey))
	m.HandleFunc("GET /admin/v1/owners/{owner}/keys/{key}", s.ofOwner(s.handleAdminKey))
	m.HandleFunc("GET /admin/v1/owners/{owner}/keys/{key}/activity", s.ofOwner(s.handleAdminKeyActivity)) // key_activity.go
	m.HandleFunc("PATCH /admin/v1/owners/{owner}/keys/{key}", s.ofOwner(s.handleAdminUpdateKey))
	m.HandleFunc("DELETE /admin/v1/owners/{owner}/keys/{key}", s.ofOwner(s.handleAdminRevokeKey))

	m.HandleFunc("GET /admin/v1/owners/{owner}/secrets", s.ofOwner(s.handleAdminSecrets)) // admin_secrets.go
	m.HandleFunc("GET /admin/v1/owners/{owner}/secrets/{secret}", s.ofOwner(s.handleAdminSecret))
	m.HandleFunc("PUT /admin/v1/owners/{owner}/secrets/{secret}", s.ofOwner(s.handleAdminPutSecret))
	m.HandleFunc("PUT /admin/v1/owners/{owner}/secrets/{secret}/value", s.ofOwner(s.handleAdminPutSecretValue))
	m.HandleFunc("DELETE /admin/v1/owners/{owner}/secrets/{secret}", s.ofOwner(s.handleAdminDeleteSecret))

	m.HandleFunc("GET /admin/v1/owners/{owner}/agent-accounts", s.ofOwner(s.handleAdminAccounts)) // agent_accounts.go
	m.HandleFunc("GET /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", s.ofOwner(s.handleAdminAccount))
	m.HandleFunc("PUT /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", s.ofOwner(s.handleAdminPutAccount))
	m.HandleFunc("PATCH /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", s.ofOwner(s.handleAdminUpdateAccount))
	m.HandleFunc("DELETE /admin/v1/owners/{owner}/agent-accounts/{agent}/{name}", s.ofOwner(s.handleAdminDeleteAccount))

	m.HandleFunc("POST /admin/v1/owners/{owner}/browser-tokens", s.ofOwner(s.handleAdminBrowserToken)) // browser_token.go
	m.HandleFunc("DELETE /admin/v1/owners/{owner}/people/{person}/browser-tokens", s.ofOwner(s.handleAdminEndBrowser))

	m.HandleFunc("GET /admin/v1/nodes", s.handleAdminNodes)
	m.HandleFunc("GET /admin/v1/nodes/{node}", s.handleAdminNode)
	m.HandleFunc("PATCH /admin/v1/nodes/{node}", s.handleAdminUpdateNode)
	m.HandleFunc("POST /admin/v1/nodes/{node}/rotate", s.handleAdminRotateNode)
	m.HandleFunc("POST /admin/v1/nodes/{node}/revoke", s.handleAdminRevokeNode)
	m.HandleFunc("POST /admin/v1/nodes/{node}/sleep", s.handleAdminNodeSleep) // nodes_sleep.go
	m.HandleFunc("DELETE /admin/v1/nodes/{node}/sleep", s.handleAdminNodeWake)
	m.HandleFunc("POST /admin/v1/nodes/{node}/drain", s.handleAdminDrainNode) // moves_ask.go
	m.HandleFunc("GET /admin/v1/nodes/{node}/drain", s.handleAdminNodeDrain)
	m.HandleFunc("POST /admin/v1/nodes/{node}/lost", s.handleAdminLoseNode) // sleeps.go
	m.HandleFunc("GET /admin/v1/nodes/{node}/lost", s.handleAdminLostNode)
	m.HandleFunc("POST /admin/v1/sandboxes/{id}/move", s.handleAdminMoveSandbox)
	m.HandleFunc("GET /admin/v1/sandboxes/{id}/move", s.handleAdminSandboxMove)

	m.HandleFunc("GET /admin/v1/join-tokens", s.handleAdminJoinTokens)
	m.HandleFunc("POST /admin/v1/join-tokens", s.handleAdminCreateJoinToken)
	m.HandleFunc("DELETE /admin/v1/join-tokens/{token}", s.handleAdminRevokeJoinToken)

	// The same for the nodes of one owner: with an owner in the path there are no
	// others, see ownerNodes.
	own := func(h http.HandlerFunc) http.HandlerFunc {
		return s.ofOwner(func(w http.ResponseWriter, r *http.Request, _ string) { h(w, r) })
	}
	m.HandleFunc("GET /admin/v1/owners/{owner}/nodes", own(s.handleAdminNodes))
	m.HandleFunc("GET /admin/v1/owners/{owner}/nodes/{node}", own(s.handleAdminNode))
	m.HandleFunc("PATCH /admin/v1/owners/{owner}/nodes/{node}", own(s.handleAdminUpdateNode))
	m.HandleFunc("POST /admin/v1/owners/{owner}/nodes/{node}/rotate", own(s.handleAdminRotateNode))
	m.HandleFunc("POST /admin/v1/owners/{owner}/nodes/{node}/revoke", own(s.handleAdminRevokeNode))
	m.HandleFunc("POST /admin/v1/owners/{owner}/nodes/{node}/sleep", own(s.handleAdminNodeSleep))
	m.HandleFunc("DELETE /admin/v1/owners/{owner}/nodes/{node}/sleep", own(s.handleAdminNodeWake))
	m.HandleFunc("GET /admin/v1/owners/{owner}/join-tokens", own(s.handleAdminJoinTokens))
	m.HandleFunc("POST /admin/v1/owners/{owner}/join-tokens", own(s.handleAdminCreateJoinToken))
	m.HandleFunc("DELETE /admin/v1/owners/{owner}/join-tokens/{token}", own(s.handleAdminRevokeJoinToken))
}

// AdminHandler is the HTTP handler of the admin address: /admin/v1, and /v1 and
// /mcp for the owner that the request names. The gateway's own Handler serves
// nothing of it.
func (s *Server) AdminHandler() http.Handler {
	return s.traced(s.counted(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		done, ok := s.admit(w, r, false)
		if !ok {
			return
		}
		defer done()
		defer s.opened(r, false, 0)()
		s.lastAnswer(w, r)
		if len(r.Header.Values("Origin")) > 0 {
			s.writeErr(w, r, &apiError{code: http.StatusForbidden, msg: "the admin API is not for browsers"})
			return
		}
		t, err := s.adminToken(r)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if !storableText(r.URL.Path) {
			s.writeErr(w, r, badBody("the path must be UTF-8 text without NUL"))
			return
		}
		c := caller{admin: t.ID, tokenID: t.ID, client: clientOf(r.UserAgent())}
		if c.actor, err = actorOf(r); err != nil {
			s.writeErr(w, r, err)
			return
		}
		next := s.admin
		if p := r.URL.Path; p == "/mcp" || strings.HasPrefix(p, "/mcp/") || strings.HasPrefix(p, "/v1/") {
			next = s.mux
			if c.owner, err = ownerIn(r.Header.Values(proto.HeaderOwner)...); err != nil {
				s.writeErr(w, r, err)
				return
			}
			switch o, err := s.cfg.Store.GetOwner(r.Context(), c.owner); {
			case err == nil:
				c.own = &o
			case !errors.Is(err, store.ErrNotFound):
				s.writeErr(w, r, s.storeErr(err))
				return
			}
			if sus := c.suspension(); sus != nil {
				if _, pattern := s.mux.Handler(r); !asleepRoutes[pattern] {
					s.writeErr(w, r, suspendedErr(sus))
					return
				}
			}
		} else if _, pattern := s.admin.Handler(r); pattern == "" {
			s.noRouteIn(s.admin, w, r)
			return
		}
		identify(r.Context(), c)
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			s.log.InfoContext(r.Context(), "admin API", "token", t.ID, "method", r.Method, "path", r.URL.Path, "owner", c.owner, "actor", c.actor)
		}
		r = r.WithContext(context.WithValue(r.Context(), callerKey, c))
		// Nothing after this needs them, least of all a node or a sandbox.
		r.Header = r.Header.Clone()
		for _, h := range []string{"Authorization", "X-API-Key", proto.HeaderOwner, proto.HeaderActor} {
			r.Header.Del(h)
		}
		s.routed(next).ServeHTTP(w, r)
	})))
}

// adminToken finds the admin token of a request. There is one answer for all
// that it isn't, an API key too.
func (s *Server) adminToken(r *http.Request) (store.AdminToken, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(tok, AdminTokenPrefix) {
		return store.AdminToken{}, &apiError{code: http.StatusUnauthorized, msg: "an admin token is needed; make one on the server with sp admin create"}
	}
	now := time.Now().UTC()
	t, err := s.cfg.Store.LookupAdminToken(r.Context(), store.HashKey(tok), now)
	if errors.Is(err, store.ErrNotFound) {
		return t, &apiError{code: http.StatusUnauthorized, msg: "invalid admin token"}
	}
	if err != nil {
		return t, s.storeErr(err)
	}
	if t.LastUsedAt == nil || now.Sub(*t.LastUsedAt) >= adminTouch {
		if err := s.cfg.Store.TouchAdminToken(r.Context(), t.ID, now); err != nil {
			s.log.Warn("the last use of an admin token is not recorded", "token", t.ID, "err", err)
		}
	}
	return t, nil
}

func actorOf(r *http.Request) (string, error) {
	v := r.Header.Values(proto.HeaderActor)
	if len(v) == 0 {
		return "", nil
	}
	if len(v) > 1 || !validActor(v[0]) {
		return "", badBody("%s must be one id of at most %d ASCII characters, without spaces", proto.HeaderActor, proto.MaxActor)
	}
	return v[0], nil
}

func validActor(a string) bool {
	return len(a) <= proto.MaxActor && !strings.ContainsFunc(a, func(c rune) bool { return c <= ' ' || c > '~' })
}

// ownerIn reads the header with the owner. A name that a new owner can't have
// comes percent-encoded.
func ownerIn(values ...string) (string, error) {
	if len(values) == 1 {
		if owner, err := url.PathUnescape(values[0]); err == nil && okOwner(owner) {
			return owner, nil
		}
	}
	return "", &apiError{code: http.StatusBadRequest, kind: proto.CodeOwnerRequired, msg: "the header " + proto.HeaderOwner + " must say which owner the request is for"}
}

// okOwner reports whether there can be an owner with that id, be it from before
// ids had rules.
func okOwner(owner string) bool { return owner != "" && len(owner) <= 1024 && storableText(owner) }

// newOwner refuses to make something for the first time for an owner whose id
// is not one. What an older owner has is reached all the same.
func (s *Server) newOwner(ctx context.Context, owner string) error {
	return s.ownErr(CheckNewOwner(ctx, s.cfg.Store, owner))
}

// ownErr is storeErr for an error that isn't an answer already.
func (s *Server) ownErr(err error) error {
	if err == nil || errors.As(err, new(*apiError)) {
		return err
	}
	return s.storeErr(err)
}

// CheckNewOwner is newOwner for commands on the server.
func CheckNewOwner(ctx context.Context, st store.Store, owner string) error {
	if ownerID.MatchString(owner) {
		return nil
	}
	_, err := st.GetOwner(ctx, owner)
	if errors.Is(err, store.ErrNotFound) {
		return badBody("an owner id must be 1 to 128 letters, digits, '.', '_', ':', '@' and '-', beginning with a letter or a digit")
	}
	return err
}

// ofOwner gives h the owner in the path.
func (s *Server) ofOwner(h func(w http.ResponseWriter, r *http.Request, owner string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		owner := r.PathValue("owner")
		if !okOwner(owner) {
			s.writeErr(w, r, badBody("bad owner id"))
			return
		}
		h(w, r, owner)
	}
}

func (s *Server) handleAdminInfo(w http.ResponseWriter, r *http.Request) {
	features := adminFeatures
	if len(s.cfg.BrowserOrigins) > 0 {
		features = append(slices.Clone(features), "browser_tokens")
	}
	writeJSON(w, http.StatusOK, proto.AdminInfo{Version: version.Version, Built: serverBuilt(), Region: s.cfg.Region, Features: features,
		EventRetentionSec: int(s.cfg.EventRetention.Seconds()), UsageGraceSec: int(store.UsageGrace.Seconds())})
}

// queryBool reads a true or false of the query; without it, it is false.
func queryBool(r *http.Request, name string) (bool, error) {
	v := r.URL.Query().Get(name)
	b, err := strconv.ParseBool(cmp.Or(v, "false"))
	if err != nil {
		return false, badBody("%s must be true or false", name)
	}
	return b, nil
}

// pageOfList is the page of all that r asks for, of those that keep wants. id
// names an entry; the cursor is that of the last one looked at, which has to
// stay in all to be found again.
func pageOfList[T any](w http.ResponseWriter, r *http.Request, all []T, id func(T) string, keep func(T) bool) ([]T, error) {
	q, limit := r.URL.Query(), defaultPage
	if v := q.Get("limit"); v != "" {
		var err error
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > maxPage {
			return nil, badBody("limit must be from 1 to %d", maxPage)
		}
	}
	if v := q.Get("cursor"); v != "" {
		after, err := base64.RawURLEncoding.DecodeString(v)
		i := slices.IndexFunc(all, func(e T) bool { return id(e) == string(after) })
		if err != nil || i < 0 {
			return nil, badBody("cursor must be the %s of an earlier answer", proto.HeaderNextCursor)
		}
		all = all[i+1:]
	}
	out := []T{}
	for i, e := range all {
		if !keep(e) {
			continue
		}
		if len(out) == limit {
			w.Header().Set(proto.HeaderNextCursor, base64.RawURLEncoding.EncodeToString([]byte(id(all[i-1]))))
			break
		}
		out = append(out, e)
	}
	return out, nil
}

// ---- keys ----

func (s *Server) adminKey(k store.APIKey) proto.AdminKey {
	out := proto.AdminKey{ID: k.ID, OwnerID: k.OwnerID, Name: k.Name, Prefix: k.Prefix, SandboxID: k.SandboxID,
		ParentID: k.ParentID, CreatedAt: k.CreatedAt.UTC(), RevokedAt: k.RevokedAt, LastUsed: keyUse(k)}
	p, err := ParseKeyPolicy(k.Policy)
	if err != nil {
		s.log.Error("the policy of an API key can't be read", "key", k.ID, "err", err)
	}
	out.Policy, out.Unreadable = p, err != nil
	return out
}

func (s *Server) handleAdminKeys(w http.ResponseWriter, r *http.Request, owner string) {
	bound, err := queryBool(r, "bound")
	state := cmp.Or(r.URL.Query().Get("state"), "active")
	if err == nil && !slices.Contains([]string{"active", "revoked", "all"}, state) {
		err = badBody("state must be active, revoked or all")
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	all, err := s.cfg.Store.ListOwnerAPIKeys(r.Context(), owner)
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	page, err := pageOfList(w, r, all, func(k store.APIKey) string { return k.ID }, func(k store.APIKey) bool {
		return (bound || k.SandboxID == "") && (state == "all" || (k.RevokedAt != nil) == (state == "revoked"))
	})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	out := make([]proto.AdminKey, len(page))
	for i, k := range page {
		out[i] = s.adminKey(k)
	}
	writeJSON(w, http.StatusOK, out)
}

// ownerKey is the key of the path, which has to be of the owner.
func (s *Server) ownerKey(r *http.Request, owner string) (store.APIKey, error) {
	k, err := s.cfg.Store.GetAPIKey(r.Context(), r.PathValue("key"))
	if errors.Is(err, store.ErrNotFound) || err == nil && k.OwnerID != owner {
		return store.APIKey{}, &apiError{code: http.StatusNotFound, msg: "this owner has no such API key"}
	}
	if err != nil {
		return store.APIKey{}, s.storeErr(err)
	}
	return k, nil
}

func checkKeyName(name string) error {
	if len(name) > maxKeyName || !storableText(name) || strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return badBody("name must be at most %d bytes of text on one line", maxKeyName)
	}
	return nil
}

// storedPolicy is p as the store keeps it, once it is known to be one that the
// owner's keys can have.
func (s *Server) storedPolicy(ctx context.Context, owner string, p *proto.KeyPolicy) (string, error) {
	stored, err := EncodeKeyPolicy(p)
	if err != nil {
		return "", badBody("policy: %v", err)
	}
	if p == nil {
		return stored, nil
	}
	if len(p.AgentAccounts) > 0 {
		have, err := s.cfg.Store.ListAgentAccounts(ctx, owner)
		if err != nil {
			return "", s.storeErr(err)
		}
		for _, name := range p.AgentAccounts {
			if !slices.ContainsFunc(have, func(a store.AgentAccount) bool { return strings.Replace(a.Name, "/", "=", 1) == name }) {
				return "", badBody("policy: this owner has no agent account %q", name)
			}
		}
	}
	if len(p.Secrets) == 0 {
		return stored, nil
	}
	have, err := s.cfg.Store.ListSecrets(ctx, owner)
	if err != nil {
		return "", s.storeErr(err)
	}
	for _, name := range p.Secrets {
		if !slices.ContainsFunc(have, func(sec store.Secret) bool { return sec.Name == name }) {
			return "", badBody("policy: this owner has no secret %q", name)
		}
	}
	return stored, nil
}

func (s *Server) handleAdminCreateKey(w http.ResponseWriter, r *http.Request, owner string) {
	var req proto.CreateKeyRequest
	err := decodeBody(r, &req)
	if err == nil {
		err = checkKeyName(req.Name)
	}
	if err == nil {
		err = s.newOwner(r.Context(), owner)
	}
	var policy string
	if err == nil {
		policy, err = s.storedPolicy(r.Context(), owner, req.Policy)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	key, shown := NewAPIKey(s.cfg.Region)
	k := store.APIKey{ID: newID("key_"), OwnerID: owner, Name: req.Name, Hash: store.HashKey(key), Prefix: shown,
		CreatedAt: time.Now().UTC().Truncate(time.Microsecond), Policy: policy}
	if err := s.cfg.Store.CreateAPIKey(r.Context(), k); err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, proto.NewKey{AdminKey: s.adminKey(k), Key: key})
}

func (s *Server) handleAdminKey(w http.ResponseWriter, r *http.Request, owner string) {
	k, err := s.ownerKey(r, owner)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.adminKey(k))
}

func (s *Server) handleAdminUpdateKey(w http.ResponseWriter, r *http.Request, owner string) {
	var req proto.UpdateKeyRequest
	err := decodeBody(r, &req)
	var k store.APIKey
	if err == nil {
		k, err = s.ownerKey(r, owner)
	}
	var policy *string
	switch {
	case err != nil:
	case req.Policy != nil && req.RemovePolicy:
		err = badBody("policy can't be used with remove_policy")
	case k.SandboxID != "" && (req.Policy != nil || req.RemovePolicy):
		err = &apiError{code: http.StatusConflict, msg: "a token for one sandbox has the policy of the key it was made with"}
	case req.Policy != nil:
		var stored string
		stored, err = s.storedPolicy(r.Context(), owner, req.Policy)
		policy = &stored
	case req.RemovePolicy:
		policy = new(string)
	}
	if err == nil && req.Name != nil {
		err = checkKeyName(*req.Name)
	}
	if err == nil {
		k, err = s.cfg.Store.UpdateAPIKey(r.Context(), k.ID, req.Name, policy)
		if errors.Is(err, store.ErrConflict) {
			err = &apiError{code: http.StatusConflict, msg: "this API key is revoked"}
		} else if err != nil {
			err = s.storeErr(err)
		}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.adminKey(k))
}

func (s *Server) handleAdminRevokeKey(w http.ResponseWriter, r *http.Request, owner string) {
	k, err := s.ownerKey(r, owner)
	if err == nil {
		if err = s.cfg.Store.RevokeAPIKey(r.Context(), k.ID, time.Now().UTC()); err != nil {
			err = s.storeErr(err)
		}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- nodes ----

func adminNode(n store.Node, l store.NodeLoad, now time.Time) proto.AdminNode {
	state := proto.NodeReady
	switch {
	case n.State == "revoked":
		state = proto.NodeRevoked
	case now.Sub(n.LastHeartbeat) > NodeTTL:
		state = proto.NodeOffline
	case n.State == proto.NodeDraining:
		state = proto.NodeDraining
	case n.State == proto.NodeClosed:
		state = proto.NodeClosed
	}
	out := proto.AdminNode{ID: n.ID, OwnerID: n.OwnerID, State: state, Cordoned: n.Cordoned, Runtime: n.Runtime, Version: n.Version, Built: builtAt(n), TooOld: TooOld(n), URL: n.URL, Sleep: SleepOf(n),
		Capacity: n.Capacity, Sandboxes: l.Sandboxes, Taken: l.Taken, CPUTemplate: n.CPUTemplate, SnapshotsShared: n.SnapshotsShared, Labels: n.Labels,
		Features: nodeFeatures(n), LastHeartbeat: n.LastHeartbeat.UTC(), TokenIssuedAt: n.TokenIssuedAt.UTC(), CreatedAt: n.CreatedAt.UTC()}
	if res, says := n.Has(); says {
		out.Resources, out.Free = &res, proto.FreeOn(res, l.Taken)
	}
	return out
}

// forOwner reports whether the route of r is about what belongs to owner: that
// for all of them is, and one for an owner only when it is that one.
func forOwner(r *http.Request, owner string) bool {
	of := r.PathValue("owner")
	return of == "" || of == owner
}

func (s *Server) handleAdminNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.Nodes(r.Context())
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	nodes = slices.DeleteFunc(nodes, func(n proto.AdminNode) bool { return !forOwner(r, n.OwnerID) })
	writeJSON(w, http.StatusOK, nodes)
}

func (s *Server) nodeOf(r *http.Request) (proto.AdminNode, error) {
	n, err := s.cfg.Store.GetNode(r.Context(), r.PathValue("node"))
	if errors.Is(err, store.ErrNotFound) || err == nil && !forOwner(r, n.OwnerID) {
		return proto.AdminNode{}, &apiError{code: http.StatusNotFound, msg: "no such node"}
	}
	var load map[string]store.NodeLoad
	if err == nil {
		load, err = s.cfg.Store.LoadByNode(r.Context())
	}
	if err != nil {
		return proto.AdminNode{}, s.storeErr(err)
	}
	return adminNode(n, load[n.ID], time.Now()), nil
}

func (s *Server) handleAdminNode(w http.ResponseWriter, r *http.Request) {
	s.answerNode(w, r, http.StatusOK, nil)
}

// answerNode does something with the node of the path and answers with what it
// is then.
func (s *Server) answerNode(w http.ResponseWriter, r *http.Request, status int, do func(n proto.AdminNode) error) {
	n, err := s.nodeOf(r)
	if err == nil && do != nil {
		if err = do(n); err == nil {
			n, err = s.nodeOf(r)
		} else if ae := (*apiError)(nil); !errors.As(err, &ae) {
			err = s.storeErr(err)
		}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	writeJSON(w, status, n)
}

func (s *Server) handleAdminUpdateNode(w http.ResponseWriter, r *http.Request) {
	var req proto.UpdateNodeRequest
	if err := decodeBody(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.answerNode(w, r, http.StatusOK, func(n proto.AdminNode) error {
		if req.Labels != nil {
			if err := SetNodeLabels(r.Context(), s.cfg.Store, n.ID, *req.Labels); err != nil {
				return err
			}
		}
		if req.Cordoned == nil {
			return nil
		}
		return s.cfg.Store.SetNodeCordoned(r.Context(), n.ID, *req.Cordoned)
	})
}

// nodeTokens is the part of the store that has the tokens of nodes; every store
// that comes with Safepit has it.
func (s *Server) nodeTokens() (store.NodeTokenStore, error) {
	if ns, ok := s.cfg.Store.(store.NodeTokenStore); ok {
		return ns, nil
	}
	return nil, &apiError{code: http.StatusNotImplemented, msg: "this store can't change the tokens of nodes"}
}

func (s *Server) handleAdminRotateNode(w http.ResponseWriter, r *http.Request) {
	s.answerNode(w, r, http.StatusAccepted, func(n proto.AdminNode) error {
		ns, err := s.nodeTokens()
		if err != nil {
			return err
		}
		if n.State == proto.NodeRevoked {
			return &apiError{code: http.StatusConflict, msg: "this node is revoked; it has to join again"}
		}
		return ns.RequestNodeTokenRotation(r.Context(), n.ID)
	})
}

func (s *Server) handleAdminRevokeNode(w http.ResponseWriter, r *http.Request) {
	force, err := queryBool(r, "force")
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.answerNode(w, r, http.StatusOK, func(n proto.AdminNode) error {
		ns, err := s.nodeTokens()
		if err != nil {
			return err
		}
		if n.Sandboxes > 0 && !force && n.State != proto.NodeRevoked {
			return &apiError{code: http.StatusConflict, kind: proto.CodeNodeInUse, msg: fmt.Sprintf("the node has %d sandboxes, which nobody could reach until it joins again; force=true revokes it anyway", n.Sandboxes)}
		}
		return ns.RevokeNodeToken(r.Context(), n.ID, time.Now().UTC())
	})
}

// ---- join tokens ----

func (s *Server) joinTokens() (store.JoinTokenStore, error) {
	if js, ok := s.cfg.Store.(store.JoinTokenStore); ok {
		return js, nil
	}
	return nil, &apiError{code: http.StatusNotImplemented, msg: "this store has no join tokens"}
}

func joinToken(t store.JoinToken) proto.JoinToken {
	return proto.JoinToken{ID: t.ID, OwnerID: t.OwnerID, MaxUses: t.MaxUses, Uses: t.Uses, CreatedAt: t.CreatedAt.UTC(), ExpiresAt: t.ExpiresAt, RevokedAt: t.RevokedAt}
}

func (s *Server) handleAdminJoinTokens(w http.ResponseWriter, r *http.Request) {
	js, err := s.joinTokens()
	var list []store.JoinToken
	if err == nil {
		if list, err = js.ListJoinTokens(r.Context()); err != nil {
			err = s.storeErr(err)
		}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	out := make([]proto.JoinToken, 0, len(list))
	for _, t := range list {
		if forOwner(r, t.OwnerID) {
			out = append(out, joinToken(t))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAdminCreateJoinToken(w http.ResponseWriter, r *http.Request) {
	var req proto.CreateJoinTokenRequest
	js, err := s.joinTokens()
	if err == nil {
		err = decodeBody(r, &req)
	}
	ttl := int(defaultJoinTTL / time.Second)
	if req.TTLSec != nil {
		ttl = *req.TTLSec
	}
	if err == nil && (ttl < 0 || ttl > maxTimeoutSec) {
		err = badBody("ttl_sec must be from 0 to %d", maxTimeoutSec)
	}
	if err == nil && (req.MaxUses < 0 || !storableInt(req.MaxUses)) {
		err = badBody("max_uses must be 0 or more")
	}
	owner := r.PathValue("owner")
	if err == nil && owner != "" {
		err = s.mayAddNode(r.Context(), owner)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	prefix := JoinTokenPrefix
	if owner != "" {
		prefix = store.OwnJoinTokenPrefix
	}
	token := NewToken(prefix, s.cfg.Region)
	t := store.JoinToken{ID: newID("jt_"), OwnerID: owner, TokenHash: store.HashJoinToken(token), CreatedAt: time.Now().UTC().Truncate(time.Microsecond), MaxUses: req.MaxUses}
	if ttl > 0 {
		end := t.CreatedAt.Add(time.Duration(ttl) * time.Second)
		t.ExpiresAt = &end
	}
	if err := js.CreateJoinToken(r.Context(), t); err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, proto.NewJoinToken{JoinToken: joinToken(t), Token: token})
}

func (s *Server) handleAdminRevokeJoinToken(w http.ResponseWriter, r *http.Request) {
	js, err := s.joinTokens()
	if err == nil {
		var t store.JoinToken
		if t, err = js.GetJoinToken(r.Context(), r.PathValue("token")); err == nil && !forOwner(r, t.OwnerID) {
			err = store.ErrNotFound
		}
		if err == nil {
			err = js.RevokeJoinToken(r.Context(), t.ID, time.Now().UTC())
		}
		if errors.Is(err, store.ErrNotFound) {
			err = &apiError{code: http.StatusNotFound, msg: "no such join token"}
		} else if err != nil {
			err = s.storeErr(err)
		}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

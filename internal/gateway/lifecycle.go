package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The life of a sandbox, apart from HTTP: REST and MCP call the same code, so
// a check made here holds on both.

// caller is who a request acts for.
type caller struct {
	owner     string
	keyID     string
	policy    *proto.KeyPolicy // nil = everything its owner may do
	sandboxID string           // the only sandbox, for a token bound to one
	tokenID   string           // what the request came with: keyID, or a token made with that key
	// admin is the admin token a request acts for the owner with (admin.go), and
	// actor who the service that has it says is behind the request. Such a
	// request has no key.
	admin, actor string
	// client is the program that it says it is. lastUsed is when the key was used
	// last, as far as that is on record, and lastMCP whether by an MCP client.
	client   *proto.ClientInfo
	lastUsed *time.Time
	lastMCP  bool
	// own is what was decided about the owner, nil when nothing was.
	own *store.Owner
}

func (c caller) suspension() *store.Suspension {
	if c.own == nil {
		return nil
	}
	return c.own.Suspension
}

// newCaller is who k acts for: itself, or the key it was made with (parent),
// in one sandbox.
func newCaller(k, parent store.APIKey) (caller, error) {
	p, err := ParseKeyPolicy(parent.Policy)
	return caller{owner: parent.OwnerID, keyID: parent.ID, policy: p, sandboxID: k.SandboxID, tokenID: k.ID, own: k.Owner, lastUsed: k.LastUsedAt, lastMCP: isMCP(StoredClient(k))}, err
}

// linkID is what a link or a token made by c depends on: it works as long as
// that is not revoked.
func (c caller) linkID() string { return cmp.Or(c.keyID, c.admin) }

func callerOf(r *http.Request) caller { c, _ := r.Context().Value(callerKey).(caller); return c }

// mayUse reports whether sb is one of the caller's: any of its owner's, or for
// a key with a policy only those it made. A bound token has only its own.
func (c caller) mayUse(sb store.Sandbox) bool {
	return sb.OwnerID == c.owner && (c.policy == nil || sb.APIKeyID == c.keyID) &&
		(c.sandboxID == "" || sb.ID == c.sandboxID)
}

// ownSandbox fetches the record of a sandbox c may use. One that waits for its
// place is errQueued, with the record once it has that and is being made.
func (s *Server) ownSandbox(ctx context.Context, c caller, id string) (store.Sandbox, error) {
	if !storableText(id) { // Postgres would call it an error
		return store.Sandbox{}, &apiError{code: http.StatusNotFound, msg: "sandbox not found"}
	}
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		if _, qerr := s.findQueued(ctx, c, id); qerr == nil {
			return store.Sandbox{}, errQueued
		} else if !errors.Is(qerr, store.ErrNotFound) {
			return store.Sandbox{}, qerr
		}
		sb, err = s.cfg.Store.GetSandbox(ctx, id) // it may have started in between
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return store.Sandbox{}, s.storeErr(err)
	}
	if err != nil || !c.mayUse(sb) {
		return store.Sandbox{}, &apiError{code: http.StatusNotFound, msg: "sandbox not found"}
	}
	if yes, err := s.starting(ctx, sb); err != nil {
		return store.Sandbox{}, s.storeErr(err)
	} else if yes {
		return sb, errQueued
	}
	return sb, nil
}

// findSandbox is ownSandbox with the connection to its node. The record comes
// with the error when only the node is missing or the sandbox was lost.
func (s *Server) findSandbox(ctx context.Context, c caller, id string) (store.Sandbox, *nodeConn, error) {
	sb, nc, err := s.findForEgress(ctx, c, id)
	if err == nil {
		s.current(ctx, nc, sb)
	}
	return sb, nc, err
}

// findForEgress is findSandbox for a caller that holds lockEgress(id), or that
// brings the secrets up to date by itself.
func (s *Server) findForEgress(ctx context.Context, c caller, id string) (store.Sandbox, *nodeConn, error) {
	sb, err := s.ownSandbox(ctx, c, id)
	if err != nil {
		return sb, nil, err
	}
	if sb, err = s.moveOver(ctx, sb); err != nil {
		return sb, nil, err
	}
	if sb.State == proto.StateLost {
		return sb, nil, lostError(sb)
	}
	nc, err := s.resolveNode(ctx, sb.NodeID)
	if err != nil {
		return sb, nil, err
	}
	s.returned(ctx, nc, sb)
	s.guarded(ctx, nc, sb)
	return sb, nc, nil
}

// listSandboxes returns the sandboxes c may use.
func (s *Server) listSandboxes(ctx context.Context, c caller) ([]store.Sandbox, error) {
	list, err := s.cfg.Store.ListSandboxes(ctx, c.owner)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list, func(sb store.Sandbox) bool { return !c.mayUse(sb) }), nil
}

// The disk a create may ask for. Nothing is reserved on the node for it.
const (
	minDiskMiB = proto.MinDiskMiB
	maxDiskMiB = proto.MaxDiskMiB
)

// create starts a sandbox for c, or has it wait for a free place. The caller
// bounds ctx with createTimeout.
func (s *Server) create(ctx context.Context, c caller, req proto.CreateSandboxRequest) (store.Sandbox, error) {
	if err := checkQueue(req); err != nil {
		return store.Sandbox{}, err
	}
	return s.createAs(ctx, c, req, &queueing{asked: req})
}

// createAs is create with q, what is known about its waiting.
func (s *Server) createAs(ctx context.Context, c caller, req proto.CreateSandboxRequest, q *queueing) (store.Sandbox, error) {
	if req.Snapshot != "" && req.Template != "" {
		return store.Sandbox{}, &apiError{code: http.StatusBadRequest, msg: "snapshot can't be used with template"}
	}
	accounts, logins, err := s.agentAuth(ctx, c, req.AgentAuth)
	if err != nil {
		return store.Sandbox{}, err
	}
	if len(logins) > 0 && req.Snapshot != "" {
		return store.Sandbox{}, &apiError{code: http.StatusBadRequest, msg: "snapshot can't be used with agent_auth of sp agent login, only with agent accounts"}
	}
	from, err := s.defaults(ctx, c, &req)
	if err != nil {
		return store.Sandbox{}, err
	}
	if req.Snapshot != "" {
		sn, err := s.readySnapshot(ctx, c, req.Snapshot)
		if err != nil {
			return store.Sandbox{}, err
		}
		from = &sn
	}
	if len(logins) > 0 && from != nil {
		return store.Sandbox{}, &apiError{code: http.StatusConflict, msg: "the default of this owner is a snapshot, and agent_auth of sp agent login can't be used with one: name a template"}
	}
	auths, err := s.authFor(ctx, c, logins)
	if err != nil {
		return store.Sandbox{}, err
	}
	return s.createWith(ctx, c, req, auths, accounts, from, q)
}

// createWith is create with the agents of the sandbox given, as logins and as
// the credentials of accounts, and the snapshot that it starts from, if any. q is
// nil for one that never waits.
func (s *Server) createWith(ctx context.Context, c caller, req proto.CreateSandboxRequest, auths []sandboxAuth, accounts []proto.Credential, from *store.Snapshot, q *queueing) (store.Sandbox, error) {
	if from != nil {
		req.Template = from.TemplateID
	}
	if req.Template == "" {
		req.Template = s.cfg.DefaultTemplate
	}
	egress, err := s.egressFor(ctx, c, req.Egress)
	if err != nil {
		return store.Sandbox{}, err
	}
	if egress, err = authEgress(egress, auths); err != nil {
		return store.Sandbox{}, err
	}
	if len(accounts) > 0 {
		egress = withAccounts(egress, accounts)
		if err := cmp.Or(checkClashes(egress.Credentials), checkAuthEgress(egress, auths)); err != nil {
			return store.Sandbox{}, err
		}
	}
	if err := checkEnv(req.Env, egress); err != nil {
		return store.Sandbox{}, err
	}
	sealed, err := s.sealPolicy(egress)
	if err != nil {
		return store.Sandbox{}, err
	}
	uses, err := s.usesOf(ctx, c.owner, egress)
	if err != nil {
		return store.Sandbox{}, err
	}
	desktop := isDesktop(req.Template)
	if desktop && req.PreviewAuth == "public" {
		return store.Sandbox{}, &apiError{code: http.StatusBadRequest, msg: "the preview of a desktop can't be public: whoever opens it controls the sandbox"}
	}
	if req.PreviewAuth == "" {
		req.PreviewAuth = "public"
		if desktop {
			req.PreviewAuth = "token"
		}
	}
	if req.PreviewAuth != "public" && req.PreviewAuth != "token" {
		return store.Sandbox{}, &apiError{code: http.StatusBadRequest, msg: "preview_auth must be \"public\" or \"token\""}
	}
	if req.DiskMiB != 0 && (req.DiskMiB < minDiskMiB || req.DiskMiB > maxDiskMiB) {
		return store.Sandbox{}, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("disk_mib must be from %d to %d", minDiskMiB, maxDiskMiB)}
	}
	if err := checkTimeout(req.TimeoutSec, "omit it"); err != nil {
		return store.Sandbox{}, err
	}
	expires, err := c.expiry(req.TimeoutSec, time.Now())
	if err != nil {
		return store.Sandbox{}, err
	}
	if err := cmp.Or(checkMetadata(req.Metadata), checkRun(req.Run)); err != nil {
		return store.Sandbox{}, err
	}
	if req.Name != "" {
		if err := checkSandboxName(req.Name); err != nil {
			return store.Sandbox{}, err
		}
	}
	if !storableText(req.Template) {
		return store.Sandbox{}, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("unknown template %q", req.Template)}
	}
	asked := req
	if from != nil {
		if req, err = fromSnapshot(req, *from, egress); err != nil {
			return store.Sandbox{}, err
		}
	} else {
		tmpl, err := s.cfg.Store.GetTemplate(ctx, req.Template)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				err = &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("unknown template %q", req.Template)}
			}
			return store.Sandbox{}, err
		}
		// Whole, so that the record has it and the limits hold on any node.
		req.VCPUs = cmp.Or(req.VCPUs, tmpl.VCPUs, proto.DefaultVCPUs)
		req.MemoryMiB = cmp.Or(req.MemoryMiB, tmpl.MemoryMiB, proto.DefaultMemoryMiB)
		req.DiskMiB = cmp.Or(req.DiskMiB, templateDiskMiB[req.Template], proto.DefaultDiskMiB)
	}
	if from == nil || from.RootOnly { // with a memory, the size is that of the memory
		l := c.limits()
		if asked.VCPUs == 0 {
			req.VCPUs = orLimit(req.VCPUs, l.MaxVCPUsPerSandbox)
		}
		if asked.MemoryMiB == 0 {
			req.MemoryMiB = orLimit(req.MemoryMiB, l.MaxMemoryMiBPerSandbox)
		}
		if asked.DiskMiB == 0 {
			req.DiskMiB = orLimit(req.DiskMiB, l.MaxDiskMiBPerSandbox)
			if from != nil {
				cfg, err := snapshotSettings(*from)
				if err != nil {
					return store.Sandbox{}, err
				}
				req.DiskMiB = max(req.DiskMiB, cfg.leastDisk(*from)) // its files need that
			}
		}
	}
	if err := checkBurst(c, req); err != nil {
		return store.Sandbox{}, err
	}
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return store.Sandbox{}, err
	}
	on, err := sideFor(c.owner, req.Placement, from, nodes)
	if err != nil {
		return store.Sandbox{}, err
	}
	nodes = slices.DeleteFunc(nodes, func(n store.Node) bool { return !on.has(n) }) // also for what is said about them below
	if from != nil {
		nodes = slices.DeleteFunc(nodes, func(n store.Node) bool { return !snapshotOn(*from, n) })
	}
	if nodes, err = canHoldAccounts(egress, nodes); err != nil {
		return store.Sandbox{}, err
	}
	if nodes, err = canRun(req.Run, nodes); err != nil {
		return store.Sandbox{}, err
	}
	idle, err := c.idleFor(c.idle(), req.IdlePauseSec)
	if err != nil {
		return store.Sandbox{}, err
	}
	sb := store.Sandbox{
		ID:          newID("sb"),
		OwnerID:     c.owner,
		Name:        req.Name,
		TemplateID:  req.Template,
		State:       proto.StateCreating,
		Metadata:    req.Metadata,
		ExpiresAt:   expires,
		PreviewAuth: req.PreviewAuth,

		APIKeyID:      c.keyID,
		EgressPolicy:  sealed,
		Uses:          uses,
		IdlePauseSec:  idle.IdlePauseSec,
		IdleDeleteSec: idle.IdleDeleteSec,
		AgentAuth:     encodeAuths(auths),

		VCPUs:     req.VCPUs,
		MemoryMiB: req.MemoryMiB,
		DiskMiB:   req.DiskMiB,
	}
	if from != nil {
		sb.FromSnapshot = from.ID
	}
	if nodes, err = canGuard(c.own, sb, nodes); err != nil {
		return store.Sandbox{}, err
	}
	if q.mayWait() {
		if w, waits, err := s.enqueue(ctx, c, sb, on, q); waits || err != nil {
			return w, err
		}
	}
	w := wantFor(c, sb, on)
	noRoom := func(err error) error {
		switch {
		case !errors.Is(err, ErrNoCapacity):
			return err
		case from != nil:
			return &apiError{code: http.StatusServiceUnavailable, msg: "no node that has the snapshot " + from.Name + " is connected with room for a sandbox; it was made on " + from.NodeID}
		case on != "":
			return &apiError{code: http.StatusServiceUnavailable, msg: "none of the own nodes of this owner is connected with room for a sandbox" + w.whyNone(nodes)}
		case w.limited():
			return &apiError{code: http.StatusServiceUnavailable, msg: "no node" + w.whose() + " is connected with room for a sandbox" + w.whyNone(nodes)}
		}
		return err
	}
	n, nc, err := s.pickNode(ctx, nodes, w)
	if err != nil {
		return store.Sandbox{}, noRoom(err)
	}
	sb.NodeID, sb.Runtime = n.ID, n.Runtime
	// One that has waited is put back or ends, which is up to who started it.
	discard := func(cause error) { s.discardSandbox(ctx, sb, cause) }
	if q.claimed() {
		sb.ID, q.node = q.id, n.ID
		discard = func(cause error) { q.cause = cause }
		err = s.place(ctx, c, sb, q)
	} else {
		err = s.createSandbox(ctx, c, sb)
		if q.mayWait() && limitOf(err) != "" { // somebody was faster
			if w, waits, qerr := s.enqueue(ctx, c, sb, on, q); waits || qerr != nil {
				return w, qerr
			}
		}
	}
	if err != nil {
		return store.Sandbox{}, err
	}
	sessions, err := s.lendAuth(ctx, sb)
	if err != nil {
		if !q.claimed() {
			s.dropCreate(ctx, sb)
		}
		return store.Sandbox{}, err
	}
	var ns proto.NodeSandbox
	path := "/internal/v1/sandboxes"
	if from != nil {
		path = "/internal/v1/snapshots/" + from.ID + "/sandboxes"
	}
	start := proto.NodeCreateRequest{
		ID: sb.ID, Template: req.Template, Env: req.Env, VCPUs: req.VCPUs, MemoryMiB: req.MemoryMiB, DiskMiB: req.DiskMiB, Egress: forNode(egress),
		Auth: sessions, IdleLimits: idle, Run: req.Run, Key: keyOf(from), BurstVCPUs: req.BurstVCPUs,
	}
	full := false
	for {
		if err = nc.do(ctx, http.MethodPost, path, start, &ns); !notTaken(err) && !lacksTemplate(err) || ctx.Err() != nil {
			break
		}
		refused := err
		full = full || isNodeFull(err)
		if nc, err = s.nextNode(ctx, &sb, nodes, w); err != nil {
			discard(refused)
			// One that has no room now may have the template.
			later := isNodeFull(refused) || lacksTemplate(refused) && (full || s.anyFull(nodes, w))
			if errors.Is(err, ErrNoCapacity) && !later {
				return store.Sandbox{}, refused // the only node that would do can't be reached, or no node has the template
			}
			return store.Sandbox{}, noRoom(err)
		}
		if q.claimed() {
			q.node = sb.NodeID
		}
	}
	if err != nil {
		discard(err)
		return store.Sandbox{}, tooOld(nc, err, "create a sandbox from a snapshot")
	}
	if err := checkTookAuth(sb, ns); err != nil {
		discard(errNotRecorded)
		return store.Sandbox{}, err
	}
	sb.State, sb.Runtime = ns.State, ns.Runtime
	if req.Run != nil {
		if err := s.recordRun(ctx, &sb, ns); err != nil {
			discard(errNotRecorded)
			return store.Sandbox{}, err
		}
	}
	if q.claimed() {
		return s.recordStarted(ctx, sb, q)
	}
	return s.recordCreated(ctx, sb, sb, "create")
}

// remove destroys a sandbox of c for good. It finishes even if the client
// leaves.
func (s *Server) remove(ctx context.Context, c caller, id string) error {
	sb, _, err := s.findSandbox(ctx, c, id)
	for try := 0; isQueued(err) && sb.ID == "" && try < 5; try++ {
		if sb, err = s.findQueued(ctx, c, id); err == nil {
			if err = s.removeQueued(ctx, sb); err == nil {
				return nil
			}
		}
		if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrConflict) {
			return err
		}
		sb, _, err = s.findSandbox(ctx, c, id) // it is starting by now, or gone
	}
	if err != nil && sb.State != proto.StateLost && (!isQueued(err) || sb.ID == "") {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteTimeout)
	defer cancel()
	return s.destroySandbox(ctx, sb, "user")
}

// fork starts a copy of sb, which findSandbox returned with its node nc. The
// caller bounds ctx with createTimeout.
//
// The copy gets the policy read here, not whatever the node has by the time it
// gets there: what was checked is what runs.
func (s *Server) fork(ctx context.Context, c caller, sb store.Sandbox, nc *nodeConn, req proto.ForkRequest) (store.Sandbox, error) {
	sb, err := s.fits(ctx, c, sb, nc, false)
	if err != nil {
		return store.Sandbox{}, err
	}
	child, egress, err := s.newFork(ctx, c, sb, req)
	if err != nil {
		return store.Sandbox{}, err
	}
	idle := idleLimits(child)

	// Same-node fork when the source node has capacity, or when we cannot
	// route cross-node (source node record missing): the node snapshots
	// locally and restores on the same node.
	srcNode, nodeErr := s.cfg.Store.GetNode(ctx, sb.NodeID)
	load, err := s.loads(ctx, nil)
	if err != nil {
		return store.Sandbox{}, err
	}
	w := wantFor(c, child, side(srcNode.OwnerID))
	_, sameNode := roomOn(srcNode, load[sb.NodeID], w.room)
	if !takesNew(srcNode) || !w.pools.Allows(srcNode.Labels) {
		sameNode = false
	}
	// refused is why the last node that was asked didn't take the child, which is
	// on record by then.
	var refused error
	giveUp := func(err error) (store.Sandbox, error) {
		if refused != nil {
			s.discardSandbox(ctx, child, refused)
		}
		return store.Sandbox{}, err
	}
	if nodeErr != nil || sameNode {
		if nodeErr == nil {
			if _, err := canGuard(c.own, child, []store.Node{srcNode}); err != nil {
				return store.Sandbox{}, err
			}
		}
		if err := s.createSandbox(ctx, c, child); err != nil {
			return store.Sandbox{}, err
		}
		var ns proto.NodeSandbox
		err := nc.do(ctx, http.MethodPost, "/internal/v1/sandboxes/"+sb.ID+"/fork", proto.NodeForkRequest{NewID: child.ID, Egress: forNode(egress), IdleLimits: idle}, &ns)
		if err == nil {
			child.State = ns.State
			return s.recordCreated(ctx, child, sb, "fork")
		}
		if refused = err; !isNodeFull(err) || nodeErr != nil || !sharesSnapshots(srcNode) {
			return giveUp(err)
		}
	}

	// Cross-node fork: both nodes must share a snapshot store and the
	// destination must have the same runtime and cpu_template.
	if !sharesSnapshots(srcNode) {
		now := " now"
		if !w.pools.Allows(srcNode.Labels) {
			now = " of this owner"
		}
		return store.Sandbox{}, &apiError{code: http.StatusConflict, msg: "node " + srcNode.ID + " takes no new sandboxes" + now + ", and a cross-node fork requires a shared snapshot store on both nodes; that one uses a node-local store"}
	}
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return giveUp(err)
	}
	if nodes, err = canHoldAccounts(egress, nodes); err != nil {
		return giveUp(err)
	}
	if nodes, err = canGuard(c.own, child, nodes); err != nil {
		return giveUp(err)
	}
	like := srcNode
	like.Runtime = sb.Runtime
	w.copyOf, w.not[sb.NodeID] = &like, true
	var private string // a node that would do, but for its snapshot store
	pick := func() (store.Node, *nodeConn, error) {
		for {
			dest, destNC, err := s.pickNode(ctx, nodes, w)
			switch {
			case errors.Is(err, ErrNoCapacity) && private != "":
				err = &apiError{code: http.StatusConflict, msg: "cross-node fork requires a shared snapshot store on both nodes; destination node " + private + " uses a node-local store"}
			case errors.Is(err, ErrNoCapacity):
				err = &apiError{code: http.StatusConflict, msg: "no other node with runtime " + sb.Runtime + " and cpu_template " + strconv.Quote(srcNode.CPUTemplate) + w.whose() + " has free capacity for a cross-node fork"}
			case err == nil && !sharesSnapshots(dest):
				private, w.not[dest.ID] = dest.ID, true
				continue
			}
			return dest, destNC, err
		}
	}
	dest, destNC, err := pick()
	if err != nil {
		return giveUp(err)
	}
	if refused != nil {
		if err := s.putOn(ctx, &child, dest); err != nil {
			return giveUp(err)
		}
	} else {
		child.NodeID, child.Runtime = dest.ID, dest.Runtime
		if err := s.createSandbox(ctx, c, child); err != nil {
			return store.Sandbox{}, err
		}
	}
	key := s.transferKey(srcNode, dest)
	var snap proto.NodeSnapshotResponse
	if err := nc.do(ctx, http.MethodPost, "/internal/v1/sandboxes/"+sb.ID+"/snapshot", proto.NodeSnapshotRequest{NewID: child.ID, Key: key}, &snap); err != nil {
		// Only the source node was asked for anything: nothing runs yet.
		s.dropCreate(ctx, child)
		s.cleanupForkSnapshots(nc, "sandboxes/"+child.ID+"/fork/")
		return store.Sandbox{}, err
	}
	if egress == nil {
		egress = snap.Egress // the record doesn't know it, the node does
	}
	var ns proto.NodeSandbox
	restore := proto.NodeRestoreRequest{
		ID:             child.ID,
		Template:       child.TemplateID,
		Env:            snap.Env,
		VCPUs:          snap.VCPUs,
		MemoryMiB:      snap.MemoryMiB,
		DiskMiB:        snap.DiskMiB,
		SizeRevert:     snap.SizeRevert,
		Egress:         forNode(egress),
		ManifestPrefix: snap.ManifestPrefix,
		Key:            key,
		IdleLimits:     idle,
	}
	for {
		if err = destNC.do(ctx, http.MethodPost, "/internal/v1/sandboxes/restore", restore, &ns); !notTaken(err) || ctx.Err() != nil {
			refused = err
			break
		}
		refused, w.not[child.NodeID] = err, true
		if dest, destNC, err = pick(); err == nil {
			err = s.putOn(ctx, &child, dest)
		} else if !isNodeFull(refused) {
			err = refused
		}
		if err != nil {
			break
		}
	}
	if err != nil {
		s.discardSandbox(ctx, child, refused)
		prefix := snap.ManifestPrefix
		if prefix == "" {
			prefix = "sandboxes/" + child.ID + "/fork/"
		}
		// The destination node cleans the prefix itself when its restore
		// fails; asking the source node covers an unreachable destination
		// (and is idempotent when the destination already cleaned up).
		s.cleanupForkSnapshots(nc, prefix)
		return store.Sandbox{}, err
	}
	child.State = ns.State
	return s.recordCreated(ctx, child, sb, "fork")
}

// recordRetries are the pauses between the attempts to store what a node has
// already done: one database hiccup should not cost a sandbox.
var recordRetries = []time.Duration{50 * time.Millisecond, 250 * time.Millisecond}

// recorded tries write as often as recordRetries says.
func (s *Server) recorded(write func() error) error {
	err := write()
	for _, pause := range recordRetries {
		if err == nil || errors.Is(err, store.ErrNotFound) {
			break
		}
		time.Sleep(pause)
		err = write()
	}
	return err
}

// recordState stores the state the node reported for sb and a usage event of
// the given kind on billed, and returns the stored record. The node has
// already acted, so a client that disconnects must not stop the bookkeeping.
// On an error the record still has its old state and nothing is billed.
func (s *Server) recordState(ctx context.Context, sb, billed store.Sandbox, kind string, evs ...store.Event) (store.Sandbox, error) {
	ctx = context.WithoutCancel(ctx)
	err := s.recorded(func() error { return s.cfg.Store.UpdateSandbox(ctx, sb, evs...) })
	if err != nil {
		s.log.ErrorContext(ctx, "store sandbox state", "sandbox", sb.ID, "state", sb.State, "err", err)
		return sb, err
	}
	s.usage(ctx, billed, kind)
	if cur, err := s.cfg.Store.GetSandbox(ctx, sb.ID); err == nil {
		return cur, nil
	}
	return sb, nil
}

// recordCreated records a sandbox its node has just started and returns it.
// Without a record that says so it is not a sandbox: one left "creating" would
// be destroyed by the reaper, one deleted meanwhile would run for ever. So it
// is taken down and the client told.
func (s *Server) recordCreated(ctx context.Context, sb, billed store.Sandbox, kind string) (store.Sandbox, error) {
	created, started := newEvent(ctx, proto.EventSandboxCreated, kind), newEvent(ctx, proto.EventSandboxStarted, kind)
	cur, err := s.recordState(ctx, sb, billed, kind, aboutSandbox(sb, created), aboutSandbox(sb, started))
	if err != nil {
		s.discardSandbox(ctx, sb, errNotRecorded)
		if errors.Is(err, store.ErrNotFound) {
			err = &apiError{code: http.StatusConflict, msg: "sandbox " + sb.ID + " was deleted while it was starting"}
		}
		return store.Sandbox{}, err
	}
	s.emit(ctx, cur, created)
	s.emit(ctx, cur, started)
	return cur, nil
}

// dropCreate removes the record of a sandbox no node was asked for yet.
func (s *Server) dropCreate(ctx context.Context, sb store.Sandbox) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	drop := func(ctx context.Context) error { return s.cfg.Store.DeleteSandbox(ctx, sb.ID) }
	if err := drop(ctx); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.ErrorContext(ctx, "delete failed sandbox", "sandbox", sb.ID, "err", err)
		s.later("the end of a create", sb.ID, drop)
	}
	s.neverStarted(ctx, sb)
}

// neverStarted takes back that a start of sb was counted.
func (s *Server) neverStarted(ctx context.Context, sb store.Sandbox) {
	if err := s.cfg.Store.ForgetStarts(ctx, sb.ID); err != nil {
		s.log.WarnContext(ctx, "a sandbox that failed counts as started", "sandbox", sb.ID, "owner", sb.OwnerID, "err", err)
	}
}

// errNotRecorded is the cause given to discardSandbox for a sandbox that runs
// on its node. The store's own error may be a failed dial, which there would
// mean that the node was never reached.
var errNotRecorded = errors.New("sandbox state not stored")

// discardTimeout bounds the cleanup of a failed create or fork; the reaper
// takes over what does not fit in it.
const discardTimeout = 5 * time.Second

// usageTimeout bounds the write of one usage event.
const usageTimeout = 5 * time.Second

// discardSandbox drops the record of a sandbox its node failed to start with
// cause. When the node refused, or was never reached, the record is all there
// is. Otherwise (the client gave up, the connection broke) the node may be
// running it: the record is expired first, so that the reaper keeps retrying,
// and only goes away once the node has confirmed the removal.
func (s *Server) discardSandbox(ctx context.Context, sb store.Sandbox, cause error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	ne := newEvent(ctx, proto.EventSandboxError, "it could not be started")
	defer s.ended(ctx, sb, ne)
	s.neverStarted(ctx, sb)
	if nodeDidNothing(cause) {
		drop := func(ctx context.Context) error {
			return s.cfg.Store.DeleteSandbox(ctx, sb.ID, aboutSandbox(sb, ne))
		}
		if err := drop(ctx); err != nil {
			s.log.ErrorContext(ctx, "delete failed sandbox", "sandbox", sb.ID, "err", err)
			if !errors.Is(err, store.ErrNotFound) {
				s.later("the end of a create", sb.ID, drop)
			}
		}
		return
	}
	if err := s.failed(ctx, sb, ne); err != nil {
		s.log.ErrorContext(ctx, "expire failed sandbox", "sandbox", sb.ID, "err", err)
		if !errors.Is(err, store.ErrNotFound) {
			// Its record may say that it runs: only the answer got lost.
			s.later("the end of a create", sb.ID, func(ctx context.Context) error { return s.failed(ctx, sb, ne) })
		}
	}
	sb.State = proto.StateError
	if err := s.destroySandbox(ctx, sb, ""); err != nil {
		s.log.WarnContext(ctx, "failed sandbox left to the reaper", "sandbox", sb.ID, "node", sb.NodeID, "err", err)
	}
}

// cleanupForkSnapshots asks a node (normally the source node whose store
// holds the blobs) to delete everything under a failed fork's prefix. Best
// effort: a failure is logged and never changes the API error.
func (s *Server) cleanupForkSnapshots(nc *nodeConn, prefix string) {
	if nc == nil || prefix == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := nc.do(ctx, http.MethodDelete, "/internal/v1/snapshots?prefix="+url.QueryEscape(prefix), nil, nil); err != nil {
		s.log.WarnContext(ctx, "cross-node fork: snapshot prefix cleanup failed", "prefix", prefix, "err", err)
	}
}

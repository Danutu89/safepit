package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/openset"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Creates that wait for a free place (CreateSandboxRequest.QueueSec). The store
// keeps the order and the request (store/queue.go); every replica looks now and
// then for one that can start, and makes it as if it had just been asked for.
//
// Who starts one has a claim on it and renews that. If the gateway goes away in
// the middle, another one finds the claim run out, clears what the node may have
// of the sandbox and puts it back in its place in the queue.

const (
	queuePoll = 2 * time.Second
	// queueClaim is how long a claim holds without being renewed.
	queueClaim = time.Minute
	// queueTries is how often a node may fail to start one, and queueRetry the
	// pause after that. That no node has room doesn't count.
	queueTries = 5
)

var queueRetry = 10 * time.Second // a variable for the tests

// Why a sandbox left the queue: the reasons of EventSandboxQueueEnded.
const (
	queueStarted = "started"
	queueTimeout = "timeout"
	queueUser    = "user"
	queueError   = "error"
)

// queueing is what createWith needs to know of a create that may wait or, with a
// claim, has waited.
type queueing struct {
	asked proto.CreateSandboxRequest // as it came

	id, claim string
	node      string // the one it was given to
	placed    func() // called once it has its place
	cause     error  // why it is no sandbox although it had one
}

func (q *queueing) mayWait() bool { return q != nil && q.claim == "" && q.asked.QueueSec != 0 }
func (q *queueing) claimed() bool { return q != nil && q.claim != "" }

var (
	// errClaimGone: somebody deleted it, or has it by now.
	errClaimGone = errors.New("the claim on a queued sandbox is gone")

	errQueued = &apiError{code: http.StatusConflict, kind: proto.CodeSandboxQueued, msg: "this sandbox waits for a free place and has not started yet: GET it to see when it has"}
)

// queuedRequest is what QueuedSandbox.Request has, encrypted.
type queuedRequest struct {
	Request proto.CreateSandboxRequest `json:"request"`
	// Admin and Actor are those of the caller, when it had no key.
	Admin string `json:"admin,omitempty"`
	Actor string `json:"actor,omitempty"`
}

func checkQueue(req proto.CreateSandboxRequest) error {
	switch {
	case req.QueueSec == 0:
	case req.QueueSec < proto.MinQueueSec || req.QueueSec > proto.MaxQueueSec:
		return badBody("queue_sec must be from %d to %d", proto.MinQueueSec, proto.MaxQueueSec)
	case req.Run != nil && req.Run.Stdin != "":
		return badBody("queue_sec can't be used with run.stdin: that is never stored, and a request that waits is")
	}
	return nil
}

// enqueue has sb, which c asked for with q, wait if it has to, and returns it. on
// is where it would go now.
func (s *Server) enqueue(ctx context.Context, c caller, sb store.Sandbox, on side, q *queueing) (store.Sandbox, bool, error) {
	b, err := json.Marshal(queuedRequest{Request: q.asked, Admin: c.admin, Actor: c.actor})
	if err != nil {
		return store.Sandbox{}, false, err
	}
	sealed, err := cluster.Encrypt(s.policyKey, string(b))
	if err != nil {
		return store.Sandbox{}, false, fmt.Errorf("seal a queued request: %w", err)
	}
	now := time.Now().UTC()
	quota := s.quotaOf(c)
	quota.OnOwn = on != ""
	placement := q.asked.Placement
	if sb.FromSnapshot != "" { // that decides
		if placement = proto.PlacementShared; quota.OnOwn {
			placement = proto.PlacementOwn
		}
	}
	w := store.QueuedSandbox{Request: sealed, Placement: placement, ExpiresAt: now.Add(time.Duration(q.asked.QueueSec) * time.Second), Sandbox: store.Sandbox{
		ID: sb.ID, OwnerID: sb.OwnerID, APIKeyID: sb.APIKeyID, Name: sb.Name, TemplateID: sb.TemplateID, FromSnapshot: sb.FromSnapshot,
		State: store.StateQueued, Metadata: sb.Metadata, PreviewAuth: sb.PreviewAuth, IdlePauseSec: sb.IdlePauseSec, IdleDeleteSec: sb.IdleDeleteSec,
		VCPUs: sb.VCPUs, MemoryMiB: sb.MemoryMiB, DiskMiB: sb.DiskMiB, CreatedAt: now, UpdatedAt: now,
	}}
	ne := newEvent(ctx, proto.EventSandboxQueued, "")
	queued, err := s.cfg.Store.EnqueueSandbox(ctx, w, quota, aboutSandbox(w.Sandbox, ne))
	if !queued || err != nil {
		return store.Sandbox{}, false, ownerErr(err)
	}
	s.ended(ctx, w.Sandbox, ne)
	s.queueSeen.Store(true)
	s.kickQueue() // a place may be free all the same: this one waits behind others
	out, err := s.findQueued(ctx, c, sb.ID)
	if err != nil { // it has started by now
		w.Sandbox.Queue = &store.QueuePlace{Position: 1, ExpiresAt: w.ExpiresAt}
		return w.Sandbox, true, nil
	}
	return out, true, nil
}

// waiting are the sandboxes of list that wait, with their places.
func waiting(list []store.QueuedSandbox) (out []store.Sandbox) {
	for _, w := range list {
		if !w.Placed {
			sb := w.Sandbox
			sb.Queue = &store.QueuePlace{Position: len(out) + 1, Seq: w.Seq, ExpiresAt: w.ExpiresAt}
			out = append(out, sb)
		}
	}
	return out
}

// queuedOf returns the sandboxes that wait and that c may use, in order.
func (s *Server) queuedOf(ctx context.Context, c caller) ([]store.Sandbox, error) {
	list, err := s.cfg.Store.ListQueued(ctx, c.owner)
	if err != nil {
		return nil, s.storeErr(err)
	}
	return slices.DeleteFunc(waiting(list), func(sb store.Sandbox) bool { return !c.mayUse(sb) }), nil
}

// findQueued returns the sandbox id of c, if it waits: else store.ErrNotFound.
func (s *Server) findQueued(ctx context.Context, c caller, id string) (store.Sandbox, error) {
	list, err := s.queuedOf(ctx, c)
	if err != nil {
		return store.Sandbox{}, err
	}
	if i := slices.IndexFunc(list, func(sb store.Sandbox) bool { return sb.ID == id }); i >= 0 {
		return list[i], nil
	}
	return store.Sandbox{}, store.ErrNotFound
}

// starting reports whether sb has waited, and its node is still making it. Until
// that is done nobody may use it: it may have to go back into the queue.
func (s *Server) starting(ctx context.Context, sb store.Sandbox) (bool, error) {
	if sb.State != proto.StateCreating {
		return false, nil
	}
	_, err := s.cfg.Store.GetQueued(ctx, sb.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func isQueued(err error) bool { return errors.Is(err, errQueued) }

// removeQueued deletes one that waits. store.ErrConflict: it is starting, and
// remove can delete it.
func (s *Server) removeQueued(ctx context.Context, sb store.Sandbox) error {
	return s.endQueued(ctx, sb, "", queueUser, "")
}

// endQueued deletes sb, which waits, and says why. With the claim it may have
// its place already.
func (s *Server) endQueued(ctx context.Context, sb store.Sandbox, claim, reason, text string) error {
	ctx = context.WithoutCancel(ctx)
	nes := []proto.NodeEvent{newEvent(ctx, proto.EventSandboxQueueEnded, reason)}
	gone := reason
	switch reason {
	case queueTimeout:
		gone = "queue_timeout"
	case queueError:
		nes = append(nes, newEvent(ctx, proto.EventSandboxError, cleanReason(text)))
	}
	nes = append(nes, newEvent(ctx, proto.EventSandboxDeleted, gone))
	var evs []store.Event
	for _, ne := range nes {
		evs = append(evs, aboutSandbox(sb, ne))
	}
	if err := s.cfg.Store.EndQueued(ctx, sb.ID, claim, evs...); err != nil {
		return err
	}
	for _, ne := range nes {
		s.ended(ctx, sb, ne)
	}
	s.kickQueue()
	return nil
}

// ---- starting them ----

// kickQueue has queueLoop look for a free place now. While nobody waits, as far
// as this replica knows, that costs the database nothing.
func (s *Server) kickQueue() {
	if !s.queueSeen.Load() {
		return
	}
	select {
	case s.queueKick <- struct{}{}:
	default:
	}
}

func (s *Server) queueLoop() {
	t := time.NewTicker(s.cfg.QueuePoll)
	defer t.Stop()
	for {
		select {
		case <-s.loopCtx.Done():
			return
		case <-s.queueKick:
		case <-t.C:
		}
		s.runQueue(s.loopCtx)
	}
}

// runQueue starts what there is a place for, and ends what waited too long.
func (s *Server) runQueue(ctx context.Context) {
	all, err := s.cfg.Store.ListQueued(ctx, "")
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "queue: list failed", "err", err)
		}
		return
	}
	s.queueSeen.Store(len(all) > 0)
	for len(all) > 0 {
		owner := all[0].Sandbox.OwnerID
		n := slices.IndexFunc(all, func(w store.QueuedSandbox) bool { return w.Sandbox.OwnerID != owner })
		if n < 0 {
			n = len(all)
		}
		if err := s.runQueueOf(ctx, owner); err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "queue: could not look at the sandboxes that wait", "owner", owner, "err", err)
		}
		all = all[n:]
	}
}

func (s *Server) runQueueOf(ctx context.Context, owner string) error {
	// The places are counted before the queue is read. The other way round, one
	// that goes back into the queue in between would free a place for the one
	// behind it.
	live, err := s.cfg.Store.LiveSandboxes(ctx, owner)
	if err != nil {
		return err
	}
	list, err := s.cfg.Store.ListQueued(ctx, owner)
	if err != nil {
		return err
	}
	for _, w := range list {
		if w.Placed && !w.Claimed(time.Now()) {
			s.inBackground(func() { s.recoverQueued(w) })
		}
	}
	own, err := s.cfg.Store.GetOwner(ctx, owner)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if own.Suspension != nil {
		return nil // its queue stands still
	}
	owned := 0
	for _, n := range live {
		owned += n
	}
	count := store.Live{Owned: owned}
	var ownReady bool // where those go that didn't say
	if own.Limits.MaxOwnSandboxes != nil {
		if count.Own, err = s.cfg.Store.OwnSandboxes(ctx, owner); err != nil {
			return err
		}
		nodes, err := s.cfg.Store.ListNodes(ctx)
		if err != nil {
			return err
		}
		on, err := sideFor(owner, "", nil, nodes)
		if err != nil {
			return err
		}
		ownReady = on != ""
	}
	full, fullSide := false, map[bool]bool{}
	if own.Limits.MaxStarts != nil {
		used, err := s.cfg.Store.StartsOfOwner(ctx, owner, time.Now())
		if err != nil {
			return err
		}
		full = !own.Limits.StartsLeft(used)
	}
	for _, w := range list {
		now := time.Now()
		if w.Placed {
			continue
		}
		if w.Claimed(now) {
			return nil // the next one is its turn's, not ours
		}
		if !now.Before(w.ExpiresAt) {
			s.expireQueued(ctx, w)
			continue
		}
		if full || w.RetryAt != nil && now.Before(*w.RetryAt) {
			continue
		}
		key := w.Sandbox.APIKeyID
		q := store.Quota{Owner: s.cfg.MaxSandboxesPerOwner, Key: s.keyMax(ctx, key),
			OnOwn: w.Placement == proto.PlacementOwn || w.Placement == "" && ownReady}
		if count.Keyed = live[key]; fullSide[q.OnOwn] || !q.Fits(own.Limits, count) {
			continue // for another key there may be a place
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch started, err := s.startQueued(ctx, w); {
		case started:
			count.Owned++
			if q.OnOwn {
				count.Own++
			}
			live[key]++
		case errors.As(err, new(*store.SuspendedError)):
			return nil
		case own.Limits.MaxOwnSandboxes != nil && (limitOf(err) == store.LimitSandboxes || limitOf(err) == store.LimitOwnSandboxes):
			fullSide[limitOf(err) == store.LimitOwnSandboxes] = true
		case limitOf(err) != "" && limitOf(err) != limitConcurrent:
			full = true
		}
	}
	return nil
}

// limitOf names the limit that err is about.
func limitOf(err error) string {
	if ae := (*apiError)(nil); errors.As(err, &ae) && ae.limit != nil {
		return ae.limit.Name
	}
	return ""
}

// keyMax is the max_concurrent of a key as it is now, 0 when it has none. What
// is wrong with the key shows when the sandbox starts.
func (s *Server) keyMax(ctx context.Context, id string) int {
	if id == "" {
		return 0
	}
	k, err := s.cfg.Store.GetAPIKey(ctx, id)
	if err != nil || k.RevokedAt != nil {
		return 0
	}
	if p, err := ParseKeyPolicy(k.Policy); err == nil && p != nil {
		return p.MaxConcurrent
	}
	return 0
}

// inBackground runs what Close waits for.
func (s *Server) inBackground(do func()) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		do()
	}()
}

func (s *Server) expireQueued(ctx context.Context, w store.QueuedSandbox) {
	claim, now := newID("claim"), time.Now().UTC()
	if _, err := s.cfg.Store.ClaimQueued(ctx, w.Sandbox.ID, claim, now, now.Add(queueClaim)); err != nil {
		return // somebody else is at it, or it is gone
	}
	if err := s.endQueued(ctx, w.Sandbox, claim, queueTimeout, ""); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.WarnContext(ctx, "queue: a sandbox that waited too long is still there", "sandbox", w.Sandbox.ID, "err", err)
	}
}

// startQueued makes the sandbox that w waits to be. It returns once that has a
// place, and goes on by itself, or with why it got none.
func (s *Server) startQueued(ctx context.Context, w store.QueuedSandbox) (started bool, err error) {
	claim, now := newID("claim"), time.Now().UTC()
	w, err = s.cfg.Store.ClaimQueued(ctx, w.Sandbox.ID, claim, now, now.Add(queueClaim))
	if err != nil {
		return false, err
	}
	placed, done := make(chan struct{}), make(chan error, 1)
	s.inBackground(func() {
		q := &queueing{id: w.Sandbox.ID, claim: claim}
		had := false
		q.placed = func() { had = true; close(placed) }
		err := s.makeQueued(w, q)
		if err != nil {
			s.failedQueued(w, q, had, err)
		}
		done <- err
	})
	select {
	case <-placed:
		return true, nil
	case err := <-done:
		// Both may be there: it was that fast.
		select {
		case <-placed:
			return true, nil
		default:
			return false, err
		}
	}
}

// makeQueued is the create that w asked for, with its claim kept alive.
func (s *Server) makeQueued(w store.QueuedSandbox, q *queueing) error {
	defer s.open.Begin(openset.Other, true)()
	ctx, cancel := context.WithTimeout(s.baseCtx, createTimeout)
	defer cancel()
	ctx, lost := context.WithCancelCause(ctx)
	defer lost(nil)
	go func() {
		t := time.NewTicker(queueClaim / 4)
		defer t.Stop()
		held := time.Now().Add(queueClaim)
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				err := s.cfg.Store.RenewQueued(ctx, q.id, q.claim, now.UTC().Add(queueClaim))
				if err == nil {
					held = now.Add(queueClaim)
				} else if errors.Is(err, store.ErrNotFound) || !now.Add(queueClaim/4).Before(held) {
					lost(errClaimGone)
					return
				}
			}
		}
	}()
	err := s.makeClaimed(ctx, w, q)
	if err != nil && errors.Is(context.Cause(ctx), errClaimGone) {
		return errClaimGone
	}
	return err
}

func (s *Server) makeClaimed(ctx context.Context, w store.QueuedSandbox, q *queueing) error {
	plain, err := cluster.Decrypt(s.policyKey, w.Request)
	var kept queuedRequest
	if err == nil {
		err = json.Unmarshal([]byte(plain), &kept)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "queue: a request can't be read", "sandbox", q.id, "err", err)
		return &apiError{code: http.StatusBadRequest, msg: "the server can't read the request any more"}
	}
	c, err := s.callerAgain(ctx, w.Sandbox, kept)
	if err != nil {
		return err
	}
	q.asked = kept.Request
	_, err = s.createAs(context.WithValue(ctx, callerKey, c), c, kept.Request, q)
	return err
}

// callerAgain is who asked for sb, with what holds for them now.
func (s *Server) callerAgain(ctx context.Context, sb store.Sandbox, kept queuedRequest) (caller, error) {
	own, err := s.cfg.Store.GetOwner(ctx, sb.OwnerID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return caller{}, err
	}
	decided := &own
	if err != nil {
		decided = nil
	}
	if sb.APIKeyID == "" {
		return caller{owner: sb.OwnerID, admin: kept.Admin, actor: kept.Actor, own: decided}, nil
	}
	k, err := s.cfg.Store.GetAPIKey(ctx, sb.APIKeyID)
	if errors.Is(err, store.ErrNotFound) || err == nil && k.RevokedAt != nil {
		return caller{}, &apiError{code: http.StatusForbidden, msg: "the API key that asked for it was revoked"}
	}
	if err != nil {
		return caller{}, err
	}
	k.Owner = decided
	return newCaller(k, k)
}

// place is createSandbox for one that has waited.
func (s *Server) place(ctx context.Context, c caller, sb store.Sandbox, q *queueing) error {
	err := s.cfg.Store.PlaceQueued(ctx, q.claim, sb, s.quotaOf(c))
	if errors.Is(err, store.ErrNotFound) {
		return errClaimGone
	}
	if err == nil {
		q.placed()
	}
	return ownerErr(err)
}

// recordStarted is recordCreated for one that has waited.
func (s *Server) recordStarted(ctx context.Context, sb store.Sandbox, q *queueing) (store.Sandbox, error) {
	ctx = context.WithoutCancel(ctx)
	nes := []proto.NodeEvent{newEvent(ctx, proto.EventSandboxQueueEnded, queueStarted),
		newEvent(ctx, proto.EventSandboxCreated, "create"), newEvent(ctx, proto.EventSandboxStarted, "create")}
	var evs []store.Event
	for _, ne := range nes {
		evs = append(evs, aboutSandbox(sb, ne))
	}
	err := s.recorded(func() error { return s.cfg.Store.StartedQueued(ctx, q.claim, sb, evs...) })
	if errors.Is(err, store.ErrConflict) {
		if cur, gerr := s.cfg.Store.GetSandbox(ctx, sb.ID); gerr != nil || cur.State != sb.State || cur.NodeID != sb.NodeID {
			return store.Sandbox{}, errClaimGone
		}
		err = nil // the answer to an earlier try got lost
	}
	if err != nil {
		q.cause = errNotRecorded
		return store.Sandbox{}, err
	}
	s.usage(ctx, sb, "create")
	for _, ne := range nes {
		s.ended(ctx, sb, ne)
	}
	return sb, nil
}

// failedQueued decides what becomes of w, which could not be started: it is
// put back, or ends.
func (s *Server) failedQueued(w store.QueuedSandbox, q *queueing, placed bool, cause error) {
	if errors.Is(cause, errClaimGone) {
		return // it is somebody else's by now, with whatever its node has
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.baseCtx), reaperDestroyTimeout)
	defer cancel()
	if placed {
		if sb, err := s.cfg.Store.GetSandbox(ctx, q.id); err == nil {
			w.Sandbox.NodeID = sb.NodeID
			if !nodeDidNothing(cmp.Or(q.cause, cause)) {
				if err := s.clearNode(ctx, sb); err != nil {
					s.log.WarnContext(ctx, "queue: a node may have a part of a sandbox that failed, will look again", "sandbox", q.id, "node", sb.NodeID, "err", err)
					s.lookSoon(ctx, q.id, q.claim)
					return
				}
			}
		} else if errors.Is(err, store.ErrNotFound) {
			// It was deleted while its node was at it.
			if err := s.clearNode(ctx, store.Sandbox{ID: q.id, NodeID: q.node}); err != nil {
				s.log.WarnContext(ctx, "queue: a sandbox that was deleted may still be on its node", "sandbox", q.id, "err", err)
			}
			return
		}
	}
	var ae *apiError
	fatal := errors.As(cause, &ae) && ae.code < http.StatusInternalServerError && ae.code != http.StatusTooManyRequests &&
		ae.retryAfter == 0 && ae.kind != proto.CodeOwnerSuspended
	tried := placed && !isNodeFull(cmp.Or(q.cause, cause)) // no room is no failure
	if tried && !fatal && w.Attempts+1 >= queueTries {
		fatal = true
	}
	if fatal {
		text := "it could not be started"
		if ae != nil {
			text = ae.msg
		}
		if err := s.endQueued(ctx, w.Sandbox, q.claim, queueError, text); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.log.ErrorContext(ctx, "queue: a sandbox that can't be started is still there", "sandbox", q.id, "err", err)
		}
		return
	}
	var again *time.Time
	if ae == nil || ae.limit == nil { // a place shows by itself
		at := time.Now().UTC().Add(queueRetry)
		again = &at
		s.log.WarnContext(ctx, "queue: a sandbox could not be started, will retry", "sandbox", q.id, "err", cause)
	}
	if err := s.cfg.Store.RequeueSandbox(ctx, q.id, q.claim, again, tried); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.WarnContext(ctx, "queue: a sandbox is not back in the queue, will look again", "sandbox", q.id, "err", err)
	}
}

// recoverQueued puts back one whose gateway went away while it started it.
func (s *Server) recoverQueued(w store.QueuedSandbox) {
	ctx, cancel := context.WithTimeout(s.baseCtx, reaperDestroyTimeout)
	defer cancel()
	id, claim, now := w.Sandbox.ID, newID("claim"), time.Now().UTC()
	w, err := s.cfg.Store.ClaimQueued(ctx, id, claim, now, now.Add(queueClaim))
	if err != nil || !w.Placed {
		if err == nil {
			_ = s.cfg.Store.RequeueSandbox(ctx, id, claim, nil, false)
		}
		return
	}
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	if errors.Is(err, store.ErrNotFound) { // an older gateway deleted it, and said so
		err = s.cfg.Store.EndQueued(ctx, id, claim)
	} else if err == nil {
		if err = s.clearNode(ctx, sb); err == nil {
			s.log.InfoContext(ctx, "queue: a sandbox whose gateway went away is back in the queue", "sandbox", id)
			err = s.cfg.Store.RequeueSandbox(ctx, id, claim, nil, false)
			s.kickQueue()
		}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.WarnContext(ctx, "queue: a sandbox whose gateway went away can't be cleared yet, will retry", "sandbox", id, "node", sb.NodeID, "err", err)
		s.lookSoon(ctx, id, claim)
	}
}

// lookSoon has recoverQueued try again with one that is placed, when its node
// may be back. If this fails, that is once the claim runs out.
func (s *Server) lookSoon(ctx context.Context, id, claim string) {
	_ = s.cfg.Store.RenewQueued(context.WithoutCancel(ctx), id, claim, time.Now().UTC().Add(queueRetry))
}

// clearNode takes sb off its node, if that has it.
func (s *Server) clearNode(ctx context.Context, sb store.Sandbox) error {
	nc, err := s.resolveNode(ctx, sb.NodeID)
	if err != nil {
		return err
	}
	err = nc.do(ctx, http.MethodDelete, "/internal/v1/sandboxes/"+sb.ID, nil, nil)
	if ae := (*apiError)(nil); errors.As(err, &ae) && ae.code == http.StatusNotFound {
		return nil
	}
	return err
}

package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Limits for owners that whoever runs the server can't trust yet
// (docs/ADMIN-API.md, Guards). The store checks starts and snapshots where it
// writes them. Here is what is open at the same moment, why nothing may start,
// and the way of all that to the nodes.

const (
	maxBlockedMessage = 500
	maxBlockedURL     = 2000
	// guardTimeout is how long a request waits until its node knows what holds.
	guardTimeout = 5 * time.Second
)

var blockedCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,49}$`)

// CheckStartsBlocked refuses what clients couldn't be shown, or would take for
// something else.
func CheckStartsBlocked(b proto.StartsBlocked) error {
	if b == (proto.StartsBlocked{}) {
		return nil
	}
	if !blockedCode.MatchString(b.Code) {
		return badBody("starts_blocked.code must be 1 to 50 of a-z, 0-9 and _, and begin with a letter")
	}
	if ownCode(b.Code) {
		return badBody("starts_blocked.code: %s is a code of Safepit, with another meaning", b.Code)
	}
	if !shownLine(b.Message, maxBlockedMessage) {
		return badBody("starts_blocked.message must be 1 to %d bytes of text on one line: the owner's clients see it", maxBlockedMessage)
	}
	if b.URL != "" {
		u, err := url.Parse(b.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || !shownLine(b.URL, maxBlockedURL) {
			return badBody("starts_blocked.url must be an https address of at most %d bytes", maxBlockedURL)
		}
	}
	return nil
}

// ownCode reports whether errors of Safepit can have the code.
func ownCode(code string) bool {
	for status := 400; status < 600; status++ {
		if codeOf(status) == code {
			return true
		}
	}
	return slices.Contains(proto.Codes, code)
}

// shownLine reports whether s is 1 to most bytes that a client can be shown.
func shownLine(s string, most int) bool {
	return strings.TrimSpace(s) != "" && len(s) <= most && storableText(s) &&
		!strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f })
}

// ---- no starts ----

func blockedErr(b proto.StartsBlocked) *apiError {
	return &apiError{code: http.StatusForbidden, kind: b.Code, msg: b.Message, url: b.URL}
}

// awake refuses a call that would have to start sb while its owner, own, may
// start nothing. The node refuses it as well, but not one from before that.
func (s *Server) awake(ctx context.Context, own *store.Owner, nc *nodeConn, sb store.Sandbox) error {
	if own == nil || own.StartsBlocked == nil {
		return nil
	}
	var ns proto.NodeSandbox
	if err := nc.do(ctx, http.MethodGet, "/internal/v1/sandboxes/"+sb.ID, nil, &ns); err != nil {
		return err
	}
	if ns.State == proto.StateRunning {
		return nil
	}
	return blockedErr(*own.StartsBlocked)
}

// errCantStart is for who opens a link: why is the owner's business.
var errCantStart = &apiError{code: http.StatusForbidden, msg: "this sandbox sleeps and can't be started now"}

// linkAwake is awake for a link to sb. A node that knows what holds sees to it
// by itself.
func (s *Server) linkAwake(ctx context.Context, nc *nodeConn, sb store.Sandbox, told bool) error {
	if told {
		return nil
	}
	own, err := s.ownerOf(ctx, sb.OwnerID)
	if err == nil {
		err = s.awake(ctx, own, nc, sb)
	}
	return forLink(err)
}

// forLink is err as whoever has a link may see it.
func forLink(err error) error {
	if ae := (*apiError)(nil); errors.As(err, &ae) && ae.code == http.StatusForbidden {
		return errCantStart
	}
	return err
}

// ownerOf is what was decided about an owner, nil for nothing.
func (s *Server) ownerOf(ctx context.Context, id string) (*store.Owner, error) {
	own, err := s.cfg.Store.GetOwner(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, s.storeErr(err)
	}
	return &own, nil
}

// use lets a call of own's clients reach sb, unless it would have to start that
// and may not, or too many are open. done ends it.
func (s *Server) use(ctx context.Context, own *store.Owner, nc *nodeConn, sb store.Sandbox) (done func(), err error) {
	if err := s.awake(ctx, own, nc, sb); err != nil {
		return nil, err
	}
	if own != nil {
		if most, ok := store.Limited(own.Limits.MaxRequests); ok {
			return s.openReqs.hold(ctx, own.ID, most)
		}
	}
	return func() {}, nil
}

// ---- requests at the same moment ----

const (
	// requestsWait is how long one over the limit waits for another to end, and
	// requestsLook how often it looks.
	requestsWait = 500 * time.Millisecond
	requestsLook = 50 * time.Millisecond
	// requestsLower is how long the store may have more than are open: calls that
	// follow each other then cost it nothing. A wait is longer.
	requestsLower = 100 * time.Millisecond
	requestsStore = 5 * time.Second
)

// openRequests counts the requests of owners that have max_requests. With
// several replicas each says in the store how many it has. That number is never
// below those open here, and goes up only as far as the limit allows for all
// replicas together.
type openRequests struct {
	// tell is store.SetRequests for this replica, nil when there is no other.
	tell func(ctx context.Context, owner string, n, most int) (bool, error)
	base func() context.Context // ends with the server
	warn func(msg string, args ...any)

	mu sync.Mutex
	of map[string]*ownerRequests
}

type ownerRequests struct {
	telling sync.Mutex // held while the store is told

	// The rest under openRequests.mu.
	open     int  // here, and those that ask the store at this moment
	told     int  // what the store has, or may have
	users    int  // who holds this without having one open
	lowering bool // lower is on its way
}

// hold counts a request of owner until done, if there may be one more. It waits
// a moment for that.
func (o *openRequests) hold(ctx context.Context, owner string, most int) (done func(), err error) {
	q := o.enter(owner)
	defer o.leave(owner, q)
	for began := time.Now(); ; {
		ok, err := o.try(ctx, owner, q, most)
		if err != nil {
			return nil, err
		}
		if ok {
			return sync.OnceFunc(func() { o.release(owner, q) }), nil
		}
		if most == 0 || time.Since(began) >= requestsWait {
			return nil, ownerErr(&store.LimitError{Name: store.LimitRequests, Max: int64(most), Used: int64(most), RetryAfter: time.Second})
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(requestsLook):
		}
	}
}

func (o *openRequests) enter(owner string) *ownerRequests {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.of == nil {
		o.of = map[string]*ownerRequests{}
	}
	q := o.of[owner]
	if q == nil {
		q = &ownerRequests{}
		o.of[owner] = q
	}
	q.users++
	return q
}

func (o *openRequests) leave(owner string, q *ownerRequests) {
	o.mu.Lock()
	defer o.mu.Unlock()
	q.users--
	o.forget(owner, q)
}

// forget drops q once there is nothing to know of it. Caller holds o.mu.
func (o *openRequests) forget(owner string, q *ownerRequests) {
	if q.users == 0 && q.open == 0 && q.told == 0 && !q.lowering {
		delete(o.of, owner)
	}
}

// takes counts one more if that needs no word of the store. Caller holds o.mu.
func (o *openRequests) takes(q *ownerRequests, most int) bool {
	if q.open >= most || o.tell != nil && (q.open >= q.told || q.told > most) {
		return false
	}
	q.open++
	return true
}

func (o *openRequests) try(ctx context.Context, owner string, q *ownerRequests, most int) (bool, error) {
	o.mu.Lock()
	ok, full := o.takes(q, most), q.open >= most
	o.mu.Unlock()
	if ok || full || o.tell == nil {
		return ok, nil
	}
	q.telling.Lock()
	defer q.telling.Unlock()
	o.mu.Lock()
	if ok = o.takes(q, most); ok || q.open >= most {
		o.mu.Unlock()
		return ok, nil
	}
	q.open++
	n := q.open
	o.mu.Unlock()
	ok, err := o.tell(ctx, owner, n, most)
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case err != nil: // it may have been written all the same
		q.told = max(q.told, n)
		q.open--
		o.lowerSoon(owner, q, requestsLower)
		return false, err
	case ok:
		q.told = n
	default:
		q.open--
	}
	return ok, nil
}

func (o *openRequests) release(owner string, q *ownerRequests) {
	o.mu.Lock()
	defer o.mu.Unlock()
	q.open--
	o.lowerSoon(owner, q, requestsLower)
	o.forget(owner, q)
}

// lowerSoon has the store told that there are fewer. Caller holds o.mu.
func (o *openRequests) lowerSoon(owner string, q *ownerRequests, after time.Duration) {
	if o.tell == nil || q.lowering || q.told <= q.open {
		return
	}
	q.lowering = true
	time.AfterFunc(after, func() { o.lower(owner, q) })
}

func (o *openRequests) lower(owner string, q *ownerRequests) {
	q.telling.Lock()
	defer q.telling.Unlock()
	o.mu.Lock()
	q.lowering = false
	n, had := q.open, q.told
	q.told = n // from here on, who wants one more waits for telling
	o.mu.Unlock()
	var err error
	if n < had {
		err = o.say(owner, n)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if err != nil && o.base().Err() == nil {
		q.told = had
		o.lowerSoon(owner, q, time.Second)
	}
	o.forget(owner, q)
}

func (o *openRequests) say(owner string, n int) error {
	ctx, cancel := context.WithTimeout(o.base(), requestsStore)
	defer cancel()
	_, err := o.tell(ctx, owner, n, store.NoLimit)
	if err != nil && o.base().Err() == nil {
		o.warn("the number of open requests is not stored, will retry", "owner", owner, "err", err)
	}
	return err
}

// again says all numbers once more, after the store has lost those of this
// replica.
func (o *openRequests) again() {
	o.mu.Lock()
	all := map[string]*ownerRequests{}
	for owner, q := range o.of {
		if q.told > 0 {
			q.users++
			all[owner] = q
		}
	}
	o.mu.Unlock()
	for owner, q := range all {
		q.telling.Lock()
		o.mu.Lock()
		n := q.told
		o.mu.Unlock()
		_ = o.say(owner, n) // else with the next change
		q.telling.Unlock()
		o.leave(owner, q)
	}
}

// ---- nodes ----

// errNotTold: the node can't be told what holds, or not yet.
var errNotTold = errors.New("the node doesn't know what holds for the sandbox")

// tellGuards tells the nodes what holds for the sandboxes whose owner changed.
func (s *Server) tellGuards(ctx context.Context) {
	list, err := s.cfg.Store.ListGuardDue(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "sandboxes whose limits changed can't be listed", "err", err)
		}
		return
	}
	byNode := map[string][]store.Sandbox{}
	for _, sb := range list {
		byNode[sb.NodeID] = append(byNode[sb.NodeID], sb)
	}
	for id, list := range byNode {
		key := "guards of " + id
		if _, busy := s.settling.LoadOrStore(key, true); busy {
			continue
		}
		go func() {
			defer s.settling.Delete(key)
			n, err := s.cfg.Store.GetNode(ctx, id)
			if err != nil || !nodeCan(n, proto.NodeFeatureGuard) {
				return // when it is upgraded
			}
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
					if err := s.tellGuard(ctx, n, nc, sb); err != nil && !errors.Is(err, errNotTold) && ctx.Err() == nil {
						s.log.WarnContext(ctx, "a node was not told what holds for a sandbox, will retry", "sandbox", sb.ID, "node", id, "err", err)
					}
				}()
			}
			wg.Wait()
		}()
	}
}

// tellGuard tells the node of sb, n, what holds for it now. One that knows only
// a part of that is told each time, as nobody can say later which part it was.
func (s *Server) tellGuard(ctx context.Context, n store.Node, nc *nodeConn, sb store.Sandbox) error {
	ctx, cancel := context.WithTimeout(ctx, guardTimeout)
	defer cancel()
	sb, err := s.cfg.Store.GetSandbox(ctx, sb.ID)
	if errors.Is(err, store.ErrNotFound) {
		return errNotTold
	}
	if err != nil {
		return err
	}
	own, err := s.ownerOf(ctx, sb.OwnerID)
	if err != nil {
		return err
	}
	all := store.GuardOf(own, sb)
	g := guardOn(all, n)
	err = nc.do(ctx, http.MethodPut, "/internal/v1/sandboxes/"+sb.ID+"/guard", g, nil)
	var ae *apiError
	if errors.As(err, &ae) && (ae.code == http.StatusNotFound || ae.code == http.StatusGone || ae.code == http.StatusConflict) {
		return errNotTold // not made yet, lost, or being rebuilt
	}
	if err != nil {
		// It may have got there, and after what another request told.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), guardTimeout)
		defer cancel()
		_ = s.cfg.Store.MarkGuarded(ctx, sb.ID, n.ID, proto.NodeGuard{})
		return err
	}
	if !knowsAll(n, guardNeeds(g)) {
		return errNotTold // the rest when it is upgraded
	}
	err = s.cfg.Store.MarkGuarded(ctx, sb.ID, n.ID, all)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) {
		return errNotTold // deleted, or it changed again and is due again
	}
	return err
}

// guarded has the node of sb know what holds before a request uses the sandbox,
// and reports whether it does. The request goes on without: awake is for that.
func (s *Server) guarded(ctx context.Context, nc *nodeConn, sb store.Sandbox) bool {
	if !sb.GuardDue {
		return true
	}
	n, err := s.cfg.Store.GetNode(ctx, sb.NodeID)
	if err == nil {
		if !nodeCan(n, proto.NodeFeatureGuard) {
			return false
		}
		err = s.tellGuard(ctx, n, nc, sb)
	}
	if err != nil && !errors.Is(err, errNotTold) && ctx.Err() == nil {
		s.log.WarnContext(ctx, "a node was not told what holds for a sandbox", "sandbox", sb.ID, "node", sb.NodeID, "err", err)
	}
	return err == nil
}

package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

// Moving a sandbox to another node: docs/design/MOVING.md, and proto/move.go for
// the calls. The gateway that leads does what store.MoveRequest asks for. While
// it moves a sandbox it holds the lease that a destroy takes too, and renews it:
// whoever else gets that lease knows that the mover is gone, and what the row of
// the sandbox says is all there is.

const (
	movesPerNode     = 4  // at a time, off one node
	takesPerNode     = 32 // that is lost: nothing of it is copied
	moveMarkTTL      = time.Minute
	moveAskLimit     = 30 * time.Second
	moveAsks         = 8                // times that a sandbox in use is asked for again in one try
	moveCopyLimit    = 15 * time.Minute // out and in: they save and read the memory
	moveSettleLimit  = 2 * time.Minute  // it may wake the sandbox
	moveCancelLimit  = 30 * time.Second
	movesKept        = 24 * time.Hour // the answers
	movesDeadEvery   = 10 * time.Second
	moveWaitLimit    = 5 * time.Minute // of a request for a sandbox that moves
	maxReplay        = 256 << 10       // of a body that is sent once more
	replayBodyLinger = time.Second
)

// moveEvery is Config.MoveCheck, and moveRetry how long a request waits after a
// try. Variables for tests.
var (
	moveEvery    = time.Second
	moveRetry    = 3 * time.Second
	movePoll     = 100 * time.Millisecond
	moveAskAgain = 150 * time.Millisecond
)

var errMoving = &apiError{code: http.StatusServiceUnavailable, kind: proto.CodeMoving, msg: "the sandbox is moving to another node, try again", retryAfter: 5}

// moves is what this gateway is at.
type moves struct {
	wakes   wakeMoves // moves_wake.go
	mu      sync.Mutex
	now     map[string]string    // sandbox -> the node that it leaves
	again   map[string]time.Time // sandbox -> not before
	settles map[string]bool      // nodes whose moves are being settled
	deadAt  time.Time
}

// moveOver returns sb once no move has it. That is a new read of the record,
// unless none had.
func (s *Server) moveOver(ctx context.Context, sb store.Sandbox) (store.Sandbox, error) {
	if sb.MoveID == "" {
		return sb, nil
	}
	limit := time.NewTimer(moveWaitLimit)
	defer limit.Stop()
	for {
		select {
		case <-time.After(movePoll):
		case <-limit.C:
			return sb, errMoving
		case <-ctx.Done():
			return sb, errMoving
		}
		cur, err := s.cfg.Store.GetSandbox(ctx, sb.ID)
		if errors.Is(err, store.ErrNotFound) {
			return sb, &apiError{code: http.StatusNotFound, msg: "sandbox not found"}
		}
		if err != nil {
			return sb, s.storeErr(err)
		}
		if cur.MoveID == "" {
			return cur, nil
		}
	}
}

// moveLoop does what was asked for, and ends the moves of a gateway that is gone.
func (s *Server) moveLoop() {
	t := time.NewTicker(s.cfg.MoveCheck)
	defer t.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-s.loopCtx.Done():
			return
		case now := <-t.C:
			if s.ha && !s.leader.Load() {
				continue
			}
			if err := s.runMoves(s.loopCtx, &wg, now); err != nil && s.loopCtx.Err() == nil {
				s.log.Warn("moves: a round failed, will retry", "err", err)
			}
		}
	}
}

func (s *Server) runMoves(ctx context.Context, wg *sync.WaitGroup, now time.Time) error {
	if now.Sub(s.moves.deadAt) >= movesDeadEvery { // only the loop uses it
		s.moves.deadAt = now
		if err := s.cfg.Store.PruneMoves(ctx, now.Add(-movesKept)); err != nil {
			return err
		}
		if err := s.endDeadMoves(ctx); err != nil {
			return err
		}
	}
	all, err := s.cfg.Store.ListMoves(ctx, "", "")
	if err != nil {
		return err
	}
	all = slices.DeleteFunc(all, func(r store.MoveRequest) bool { return r.State != store.MoveWaiting })
	if len(all) == 0 {
		return nil
	}
	old, other, err := s.olderReplica(ctx)
	if err != nil {
		return err
	}
	if old != "" {
		for _, r := range all {
			s.answerMove(ctx, r, &apiError{code: http.StatusConflict, msg: "the gateway " + old + " is of a version that doesn't know about moves: upgrade it first"})
		}
		return nil
	}
	for _, r := range all {
		if r.Lost && other != "" {
			// One from before /sleeps has the lost node wake a sandbox without a word in
			// the row, which a takeover would not notice.
			s.answerMove(ctx, r, errors.New("the gateway "+other+" is of another version: nothing is taken from a lost node before all are of one"))
			continue
		}
		if !s.moves.begin(r, now) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			do := func() (string, error) { return s.move(ctx, r, false) }
			if r.Lost {
				do = func() (string, error) { return s.takeOver(ctx, r) }
			}
			to, err := do()
			s.moves.end(r.SandboxID)
			if ctx.Err() != nil {
				return // the next gateway goes on
			}
			if r.To = to; err == nil {
				s.log.InfoContext(ctx, "moved a sandbox", "sandbox", r.SandboxID, "from", r.From, "to", to, "check", r.Check)
			}
			s.answerMove(ctx, r, err)
		}()
	}
	return nil
}

// begin reports whether r may start now.
func (m *moves) begin(r store.MoveRequest, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.now[r.SandboxID] != "" || now.Before(m.again[r.SandboxID]) {
		return false
	}
	n := 0
	for _, from := range m.now {
		if from == r.From {
			n++
		}
	}
	if n >= movesPerNode && !r.Lost || n >= takesPerNode {
		return false
	}
	if m.now == nil {
		m.now, m.again = map[string]string{}, map[string]time.Time{}
	}
	m.now[r.SandboxID] = r.From
	return true
}

func (m *moves) end(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.now, id)
	now := time.Now()
	maps.DeleteFunc(m.again, func(_ string, at time.Time) bool { return at.Before(now) })
	m.again[id] = now.Add(moveRetry)
}

// moveRefused is why no try will do.
type moveRefused struct{ error }

// answerMove records how a try of r went: err may be one that a later try
// doesn't have, until r.Until.
func (s *Server) answerMove(ctx context.Context, r store.MoveRequest, err error) {
	var no moveRefused
	switch {
	case err == lostWithNode{}:
		r.State, r.Note = store.MoveLost, err.Error()
	case err == nil && r.Check:
		r.State, r.Note = store.MoveChecked, ""
	case err == nil:
		r.State, r.Note = store.MoveDone, ""
	case errors.As(err, &no) || time.Now().After(r.Until):
		r.State, r.Note = store.MoveFailed, err.Error()
	case r.Note == err.Error():
		return
	default:
		r.Note = err.Error()
	}
	if err := s.cfg.Store.AnswerMove(ctx, r); err != nil && !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
		s.log.WarnContext(ctx, "moves: the answer is not in the store", "sandbox", r.SandboxID, "err", err)
	}
}

// olderReplica names a live gateway from before moves: it would send requests
// to the node that a sandbox has left. Those have no version in their row. other is
// one of another version than this.
func (s *Server) olderReplica(ctx context.Context) (old, other string, err error) {
	if s.replicaStore == nil {
		return "", "", nil
	}
	live, err := s.replicaStore.ListReplicas(ctx, time.Now().UTC().Add(-replicaTTL))
	if err != nil {
		return "", "", err
	}
	for _, r := range live {
		if r.Version == "" {
			return r.ID, r.ID, nil
		}
		if r.Version != version.Version {
			other = r.ID
		}
	}
	return "", other, nil
}

// moveCall makes one of the calls of proto/move.go.
func moveCall(ctx context.Context, nc *nodeConn, limit time.Duration, id, step string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return nc.do(ctx, http.MethodPost, "/internal/v1/sandboxes/"+id+"/move/"+step, in, out)
}

func moveCode(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.kind
	}
	return ""
}

// move does r, or says why not, and returns the node that it chose. toWake is for
// a sandbox that sleeps and has no room to wake where it is: one that is awake by
// now stays.
func (s *Server) move(ctx context.Context, r store.MoveRequest, toWake bool) (to string, err error) {
	id := r.SandboxID
	m := newID("move")
	ctx, release, err := s.holdSandbox(ctx, id, m)
	if err != nil {
		return "", err
	}
	defer release()
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "", moveRefused{errors.New("the sandbox is gone")}
	case err != nil:
		return "", err
	case sb.NodeID != r.From && r.To != "" && sb.NodeID == r.To, sb.NodeID != r.From && r.To == "":
		return sb.NodeID, nil // an earlier try did it, and could not say so
	case sb.NodeID != r.From:
		return "", moveRefused{errors.New("the sandbox is on the node " + sb.NodeID + " now")}
	case sb.MoveID != "":
		return "", errMoving // endDeadMoves gets to it
	case sb.State == proto.StateLost, sb.State == proto.StateError:
		return "", moveRefused{errors.New("the sandbox is in the state " + sb.State)}
	case !canBeLost(sb):
		return "", errors.New("the sandbox is in the state " + sb.State)
	}
	from, err := s.cfg.Store.GetNode(ctx, r.From)
	if err != nil {
		return "", err
	}
	if from.OwnerID != "" {
		return "", moveRefused{errOwnNode}
	}
	if !nodeCan(from, proto.NodeFeatureMove) {
		return "", moveRefused{errors.New("the node " + from.ID + " is of a version that can't move sandboxes: upgrade it first")}
	}
	a, err := s.resolveNode(ctx, r.From)
	if err != nil {
		return "", err
	}

	// Whatever is said below, it ends with a settle.
	var b *nodeConn
	mine := true // the sandbox is a's
	defer func() {
		if b != nil {
			s.settleMove(ctx, b, id, m, !mine)
		}
		s.settleMove(ctx, a, id, m, mine)
	}()
	var offer proto.MoveOffer
	if err := moveCall(ctx, a, moveAskLimit, id, "ask", proto.MoveAsk{MoveID: m}, &offer); err != nil {
		return "", refusedFor(err)
	}
	if toWake && offer.State != proto.StateHibernated {
		return r.From, nil
	}
	if b, err = s.reserveMove(ctx, sb, from, r, m, offer, toWake); err != nil {
		return "", err
	}
	// A short command may be over in a moment, and out waits for one itself.
	for i := 0; len(offer.Open) > 0 && !r.Force && i < moveAsks; i++ {
		select {
		case <-time.After(moveAskAgain):
		case <-ctx.Done():
			return b.id, ctx.Err()
		}
		offer.Open = nil // json would add to it
		if err := moveCall(ctx, a, moveAskLimit, id, "ask", proto.MoveAsk{MoveID: m}, &offer); err != nil {
			return b.id, refusedFor(err)
		}
	}
	if len(offer.Open) > 0 && !r.Force {
		return b.id, fmt.Errorf("in use: %s", openKinds(offer.Open))
	}
	if r.Check {
		return b.id, nil
	}

	if err := s.cfg.Store.BeginMove(ctx, id, m, from.ID, b.id); err != nil {
		return b.id, fmt.Errorf("the sandbox changed meanwhile: %w", err)
	}
	name := b.id
	key := make([]byte, 32) // for this one bundle; nobody keeps it
	rand.Read(key)
	var bundle proto.MoveBundle
	err = moveCall(ctx, a, moveCopyLimit, id, "out", proto.MoveOut{MoveID: m, To: b.id, Key: key, Force: r.Force}, &bundle)
	if err == nil {
		err = moveCall(ctx, b, moveCopyLimit, id, "in", proto.MoveIn{MoveID: m, Key: key, State: bundle.State, Sealed: bundle.Sealed}, nil)
	}
	if err == nil {
		err = ctx.Err() // the lease may be somebody else's by now
	}
	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveCancelLimit)
	defer cancel()
	if err != nil {
		if cerr := s.recorded(func() error { return s.cfg.Store.CancelMove(after, id, m) }); cerr != nil {
			s.log.WarnContext(ctx, "moves: a move that failed is not cancelled yet", "sandbox", id, "err", cerr)
			b, a = nil, nil // the row decides, once somebody can read it
		}
		if moveCode(err) == proto.CodeMoveBusy {
			err = errors.New("in use")
		}
		return name, err
	}
	err = s.cfg.Store.FinishMove(after, id, m)
	if err != nil {
		// It may have happened all the same.
		var cur store.Sandbox
		if rerr := s.recorded(func() (e error) { cur, e = s.cfg.Store.GetSandbox(after, id); return e }); rerr != nil {
			s.log.WarnContext(ctx, "moves: the store does not say whose a sandbox is, will look again", "sandbox", id, "err", errors.Join(err, rerr))
			b, a = nil, nil
			return name, err
		}
		if cur.NodeID != name {
			_ = s.cfg.Store.CancelMove(after, id, m)
			return name, err
		}
	}
	mine = false
	return name, nil
}

func refusedFor(err error) error {
	if moveCode(err) == proto.CodeMoveUnable {
		return moveRefused{err}
	}
	return err
}

func openKinds(open map[string]int) string {
	var parts []string
	for _, kind := range slices.Sorted(maps.Keys(open)) {
		parts = append(parts, fmt.Sprintf("%d %s", open[kind], kind))
	}
	return strings.Join(parts, ", ")
}

// reserveMove returns a node that takes sb and holds a place for it: r.To, or
// the one that Pick chooses. The place is one to run in if sb runs, or toWake.
func (s *Server) reserveMove(ctx context.Context, sb store.Sandbox, from store.Node, r store.MoveRequest, m string, offer proto.MoveOffer, toWake bool) (*nodeConn, error) {
	to, on := r.To, side(from.OwnerID)
	w := placing{on: on, runtime: from.Runtime, like: &from, not: map[string]bool{}}
	if r.Avoid != "" {
		if err := w.avoid.Set(r.Avoid); err != nil {
			return nil, moveRefused{fmt.Errorf("which nodes it must not go to: %w", err)}
		}
	}
	own, err := s.ownerOf(ctx, sb.OwnerID)
	if err != nil {
		return nil, err
	}
	w.pools = poolsOf(own, on)
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var can []store.Node
	for _, n := range nodes {
		if n.ID != from.ID && on.has(n) && (to == "" || n.ID == to) && n.Runtime == from.Runtime && nodeCan(n, proto.NodeFeatureMove) && n.State != "revoked" {
			can = append(can, n)
		}
	}
	if len(can) == 0 {
		if to != "" {
			return nil, moveRefused{errors.New("there is no other node " + to + " with the runtime " + from.Runtime + " that can take sandboxes from others")}
		}
		return nil, moveRefused{errors.New("no other node has the runtime " + from.Runtime + " and can take sandboxes from others")}
	}
	can = slices.DeleteFunc(can, func(n store.Node) bool { return n.Labels.Match(w.avoid) })
	if len(can) == 0 {
		return nil, moveRefused{errors.New("every other node with the runtime " + from.Runtime + " that can take sandboxes has the labels " + r.Avoid + " too")}
	}
	some := len(can)
	can = slices.DeleteFunc(can, func(n store.Node) bool { return !w.pools.Allows(n.Labels) })
	if len(can) == 0 {
		return nil, moveRefused{fmt.Errorf("its owner may use none of the %d nodes that could take it: see the pools of the owner", some)}
	}
	load, err := s.loads(ctx, can)
	if err != nil {
		return nil, err
	}
	if toWake || offer.State == proto.StateRunning {
		w.room = proto.RoomOf(sb.VCPUs, sb.MemoryMiB)
	}
	var why []string
	unable := 0
	for len(w.not) < len(can) {
		n, err := Pick(can, w, load, func(id string) bool { return s.nodeConnected(ctx, id) }, time.Now())
		if err != nil {
			why = append(why, "no other node"+w.whose()+" is ready and has room")
			break
		}
		w.not[n.ID] = true
		b, err := s.resolveNode(ctx, n.ID)
		if err == nil {
			if err = moveCall(ctx, b, moveAskLimit, sb.ID, "reserve", proto.MoveReserve{MoveID: m, Needs: offer.Needs, Wake: toWake}, nil); err == nil {
				return b, nil
			}
			s.settleMove(ctx, b, sb.ID, m, false) // it may hold a place all the same
		}
		if moveCode(err) == proto.CodeMoveUnable {
			unable++
		}
		why = append(why, n.ID+": "+err.Error())
	}
	err = errors.New(strings.Join(why, "; "))
	if unable == len(why) {
		return nil, moveRefused{err}
	}
	return nil, err
}

// settleMove tells a node how the move m ended, and records the state that a
// sandbox of its own has now. A node that doesn't hear it asks with its
// heartbeats (settleMoves).
func (s *Server) settleMove(ctx context.Context, nc *nodeConn, id, m string, yours bool) {
	if nc == nil {
		return
	}
	limit := moveSettleLimit
	if ctx.Err() != nil {
		limit = moveCancelLimit
	}
	ctx = context.WithoutCancel(ctx)
	var got proto.MoveSettled
	if err := moveCall(ctx, nc, limit, id, "settle", proto.MoveSettle{MoveID: m, Yours: yours}, &got); err != nil {
		s.log.WarnContext(ctx, "moves: a node was not told how a move ended, will be with a heartbeat", "sandbox", id, "node", nc.id, "err", err)
		return
	}
	if got.Error != "" {
		s.log.WarnContext(ctx, "moves: a sandbox does not run after its move, its next use tries again", "sandbox", id, "node", nc.id, "err", got.Error)
	}
	if !yours || got.State == "" {
		return
	}
	cur, err := s.cfg.Store.GetSandbox(ctx, id)
	if err != nil || cur.NodeID != nc.id || cur.State == got.State || !canBeLost(cur) {
		return
	}
	cur.State = got.State
	if err := s.cfg.Store.UpdateSandbox(ctx, cur); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.WarnContext(ctx, "moves: the state of a sandbox is not in the store", "sandbox", id, "err", err)
	}
}

// holdSandbox takes the lease of a sandbox and renews it until release. The
// context that it returns ends when the lease is lost. errBusy: somebody has it.
func (s *Server) holdSandbox(ctx context.Context, id, holder string) (context.Context, func(), error) {
	leases, ok := s.cfg.Store.(store.LeaseStore)
	if !ok {
		return ctx, func() {}, nil
	}
	mark := destroyMark(id)
	got, err := leases.AcquireLease(ctx, mark, holder, moveMarkTTL, time.Now())
	if err != nil {
		return ctx, nil, err
	}
	if !got {
		return ctx, nil, errSandboxHeld
	}
	ctx, cancel := context.WithCancel(ctx)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		t := time.NewTicker(moveMarkTTL / 6)
		defer t.Stop()
		last := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			rctx, done := context.WithTimeout(ctx, moveMarkTTL/6)
			ok, err := leases.RenewLease(rctx, mark, holder, moveMarkTTL, time.Now())
			done()
			if ok && err == nil {
				last = time.Now()
			} else if err == nil || time.Since(last) > moveMarkTTL/2 {
				cancel()
				return
			}
		}
	}()
	return ctx, func() {
		cancel()
		<-gone
		rctx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		_ = leases.ReleaseLease(rctx, mark, holder)
	}, nil
}

var errSandboxHeld = errors.New("the sandbox is being deleted or moved")

// endDeadMoves cancels the moves whose gateway is gone.
func (s *Server) endDeadMoves(ctx context.Context) error {
	list, err := s.cfg.Store.ListMoving(ctx)
	if err != nil {
		return err
	}
	for _, sb := range list {
		if err := s.endDeadMove(ctx, sb); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) endDeadMove(ctx context.Context, sb store.Sandbox) error {
	hctx, release, err := s.holdSandbox(ctx, sb.ID, newID("settle"))
	if errors.Is(err, errSandboxHeld) {
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	if err := s.cfg.Store.CancelMove(hctx, sb.ID, sb.MoveID); errors.Is(err, store.ErrNotFound) {
		return nil // it ended just now
	} else if err != nil {
		return err
	}
	s.log.WarnContext(ctx, "moves: a move whose gateway is gone was cancelled", "sandbox", sb.ID, "from", sb.NodeID, "to", sb.MoveTo)
	for id, yours := range map[string]bool{sb.NodeID: true, sb.MoveTo: false} {
		if nc, err := s.resolveNode(hctx, id); err == nil {
			s.settleMove(hctx, nc, sb.ID, sb.MoveID, yours)
		}
	}
	return nil
}

// settleMoves answers a node that says in a heartbeat which moves it is in, in
// the background: those that nobody drives any more are over.
func (s *Server) settleMoves(nodeID string, in map[string]string) {
	if len(in) == 0 {
		return
	}
	s.moves.mu.Lock()
	defer s.moves.mu.Unlock()
	if s.moves.settles[nodeID] {
		return
	}
	if s.moves.settles == nil {
		s.moves.settles = map[string]bool{}
	}
	s.moves.settles[nodeID] = true
	go func() {
		defer func() {
			s.moves.mu.Lock()
			defer s.moves.mu.Unlock()
			delete(s.moves.settles, nodeID)
		}()
		for id, m := range in {
			if err := s.settleReported(s.baseCtx, nodeID, id, m); err != nil {
				if s.baseCtx.Err() == nil {
					s.log.Warn("moves: could not tell a node how a move ended, will retry", "node", nodeID, "sandbox", id, "err", err)
				}
				return
			}
		}
	}()
}

func (s *Server) settleReported(ctx context.Context, nodeID, id, m string) error {
	if !storableText(id) || !storableText(m) {
		return errors.New("a move has a NUL in its name")
	}
	ctx, release, err := s.holdSandbox(ctx, id, newID("settle"))
	if errors.Is(err, errSandboxHeld) {
		return nil // whoever has it tells the node
	}
	if err != nil {
		return err
	}
	defer release()
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && sb.MoveID == m {
		if err := s.cfg.Store.CancelMove(ctx, id, m); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	nc, nerr := s.resolveNode(ctx, nodeID)
	if nerr != nil {
		return nerr
	}
	s.settleMove(ctx, nc, id, m, err == nil && sb.NodeID == nodeID)
	return nil
}

// ---- requests that meet a move ----

// sandboxOfPath is the id in the path of a call to a node.
func sandboxOfPath(path string) string {
	rest, ok := strings.CutPrefix(path, "/internal/v1/sandboxes/")
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, "/")
	return id
}

// movedAway reports whether resp is a node's word that the sandbox of req is on
// its way to another one. The calls of the move itself have to see it.
func movedAway(req *http.Request, resp *http.Response) bool {
	return resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(proto.HeaderMoving) != "" &&
		!strings.Contains(req.URL.Path, "/move/")
}

// follow sends req, which a node did not take because its sandbox moves, to the
// node that has it then. Between the row and the nodes there is a moment when
// neither takes it: it tries again.
func (s *Server) follow(req *http.Request, body *replayBody, resp *http.Response) (*http.Response, error) {
	id := sandboxOfPath(req.URL.Path)
	if id == "" || s.cfg.Store == nil {
		body.release()
		return resp, nil
	}
	ctx, cancel := context.WithTimeout(req.Context(), moveWaitLimit)
	defer cancel()
	for {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		again := req.Clone(context.WithValue(req.Context(), followed{}, true))
		if body != nil {
			b := body.again()
			if b == nil {
				return movingAnswer(req), nil
			}
			body = newReplayBody(b)
			again.Body = body
		}
		nc, err := s.whereNow(ctx, id)
		if err != nil {
			body.drop()
			return movingAnswer(req), nil
		}
		nc.sign(again)
		if u, err := url.Parse(nc.base); err == nil {
			if again.Host == again.URL.Host {
				again.Host = u.Host
			}
			again.URL.Scheme, again.URL.Host = u.Scheme, u.Host
		}
		if resp, err = nc.client.Transport.RoundTrip(again); err != nil || !movedAway(again, resp) {
			body.release()
			return resp, err
		}
		select {
		case <-time.After(movePoll):
		case <-ctx.Done(): // the next look at the row says so
		}
	}
}

// whereNow is the way to the sandbox once no move has it.
func (s *Server) whereNow(ctx context.Context, id string) (*nodeConn, error) {
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	if err == nil {
		sb, err = s.moveOver(ctx, sb)
	}
	if err != nil {
		return nil, err
	}
	return s.resolveNode(ctx, sb.NodeID)
}

// followed marks a request of follow, which looks at the answer itself.
type followed struct{}

// movingAnswer is what a node says, for a request that can't follow its sandbox:
// whoever sent it may do so again.
func movingAnswer(req *http.Request) *http.Response {
	const text = `{"error":"the sandbox is moving to another node, try again","code":"` + proto.CodeMoving + `"}` + "\n"
	return &http.Response{Status: "503 Service Unavailable", StatusCode: http.StatusServiceUnavailable, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}, "Retry-After": {"5"}}, Body: io.NopCloser(strings.NewReader(text)),
		ContentLength: int64(len(text)), Request: req}
}

// replayBody is the body of a request that may be sent once more: it keeps what
// was read of it, up to maxReplay, and is not closed before release.
type replayBody struct {
	mu     sync.Mutex
	from   io.ReadCloser
	read   []byte
	lost   bool // more than maxReplay was read
	kept   bool
	closed chan struct{} // by the first transport, which reads no more
	once   sync.Once
}

func newReplayBody(b io.ReadCloser) *replayBody {
	return &replayBody{from: b, kept: true, closed: make(chan struct{})}
}

func (b *replayBody) Read(p []byte) (int, error) {
	n, err := b.from.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.kept || b.lost {
		return n, err
	}
	if len(b.read)+n > maxReplay {
		b.read, b.lost = nil, true
		return n, err
	}
	b.read = append(b.read, p[:n]...)
	return n, err
}

func (b *replayBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	b.mu.Lock()
	kept := b.kept
	b.mu.Unlock()
	if kept {
		return nil
	}
	return b.from.Close()
}

// release: it is not sent again.
func (b *replayBody) release() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.kept, b.read = false, nil
	b.mu.Unlock()
	select {
	case <-b.closed:
		b.from.Close()
	default:
	}
}

// drop ends a body that nobody read.
func (b *replayBody) drop() {
	if b != nil {
		b.release()
		b.from.Close()
	}
}

// again is the whole body, nil when it isn't there any more.
func (b *replayBody) again() io.ReadCloser {
	t := time.NewTimer(replayBodyLinger)
	defer t.Stop()
	select {
	case <-b.closed:
	case <-t.C: // its transport still reads: from a slow client
		b.release()
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lost {
		b.from.Close()
		return nil
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(strings.NewReader(string(b.read)), b.from), b.from}
}

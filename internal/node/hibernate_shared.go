package node

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// A sleeping sandbox outlives its node (docs/design/SEALED-SNAPSHOTS.md, "What M3
// adds"). Beside the snapshot in the shared bucket is what another node needs to
// wake it, sealed with the sandbox's key as the bundle of a move is:
//
//	sandboxes/<id>/sleep/<number>-<id of the record>
//
// Each record has a name of its own, so one that is written late takes the place of
// no other. The gateway has in the row which one counts. Before the guest runs, the
// node has that cleared: from then on nobody takes the sandbox, and if the gateway
// says that somebody did, the node forgets it.
//
// What a node says of a sandbox is numbered. The numbers are microseconds of its
// clock, or one more than the last: they go up without being written down, also over
// a restart, and a report that comes late has a lower one.

const (
	sleepHeader = "Safepit sleeping sandbox v1\n"
	sleepLabel  = "sleep record"

	// sleepPutTimeout bounds writing one record.
	sleepPutTimeout = 15 * time.Second
	// tellTimeout bounds one report of the loop.
	tellTimeout = 10 * time.Second
)

// sleepsEvery is how often the loop looks for what it could not write or tell, and
// awakeRetry how long a wake waits between two tries to reach a gateway. Variables
// for tests.
var (
	sleepsEvery = 5 * time.Second
	awakeRetry  = 100 * time.Millisecond
)

// nap is what the gateway has to know of how a sandbox sleeps.
type nap struct {
	mu sync.Mutex
	id string // of its record in the bucket, "" = none
	at int64  // the number in the record's name
	n  int64  // the last number that was used
	// tell: the gateway doesn't know yet.
	tell bool
	// loose: the bucket may have a record that this process doesn't know of. It has
	// to be told off as one that it knows.
	loose bool
	// litter: older records may be there.
	litter bool
	// unsure: the record is from the process before, and may be gone.
	unsure bool
	// after is when writing one is tried again.
	after time.Time
}

// next is a number above all before it. Caller holds mu.
func (p *nap) next() int64 {
	p.n = max(p.n+1, time.Now().UnixMicro())
	return p.n
}

type naps struct {
	kick chan struct{} // wakes the loop
	mu   sync.Mutex
	// marked are sandboxes that a start found with a .stale mark: their snapshots
	// go once a gateway says that they are not another node's.
	marked []string
}

func (n *Node) kickSleeps() {
	select {
	case n.naps.kick <- struct{}{}:
	default:
	}
}

// sharesSleeps reports whether other nodes can wake what sleeps here: through a
// bucket, with a runtime that moves sandboxes, once there is a gateway.
func (n *Node) sharesSleeps() bool {
	return n.couldShare() && n.records != nil && n.records.err == nil && n.keys.link.Load() != nil
}

func (n *Node) couldShare() bool {
	_, sealing := n.cfg.Snapshots.(sealing)
	_, moves := n.cfg.Runtime.(runtime.Mover)
	return sealing && moves
}

func sleepPrefix(id string) string { return sandboxSpace(id) + "sleep/" }

func sleepKey(id string, at int64, record string) string {
	return fmt.Sprintf("%s%019d-%s", sleepPrefix(id), at, record)
}

// parseSleepKey undoes sleepKey.
func parseSleepKey(id, key string) (at int64, record string, ok bool) {
	name, ok := strings.CutPrefix(key, sleepPrefix(id))
	num, record, dash := strings.Cut(name, "-")
	at, err := strconv.ParseInt(num, 10, 64)
	return at, record, ok && dash && err == nil && sleepKey(id, at, record) == key
}

// shareRecord writes r, a record of e that is about to be on disk, into the bucket.
// done has to be called with whether it got there. If the bucket or the key can't be
// had, a sandbox that falls asleep does so all the same, and the loop tries again. A
// change to one that sleeps is an error then: another node would wake it with what
// was before. Caller holds e.op.
func (n *Node) shareRecord(e *entry, r *hibernateRecord) (done func(saved bool), err error) {
	p := &e.nap
	p.mu.Lock()
	defer p.mu.Unlock()
	r.Sleep, r.SleepAt = p.id, p.at
	if !n.sharesSleeps() || n.moves.of(e.id) != nil { // one that moves goes in the bundle
		return func(bool) {}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), sleepPutTimeout)
	defer cancel()
	next := *r
	next.Sleep, next.SleepAt = newSleepID(), p.next()
	key := sleepKey(e.id, next.SleepAt, next.Sleep)
	sealed, err := n.sealSleep(ctx, e, &next, key)
	if err == nil && sealed == nil {
		return func(bool) {}, nil // no gateway has keys
	}
	if err == nil {
		p.loose = true
		_, err = n.cfg.Snapshots.Put(ctx, key, strings.NewReader(string(sealed)))
	}
	if err != nil {
		if p.id != "" {
			p.tell, p.litter = true, true // it may have got there all the same
			return nil, fmt.Errorf("node: the bucket's record of a sandbox that sleeps: %w", err)
		}
		n.log.WarnContext(ctx, "a sandbox that falls asleep can't be woken by another node yet", "sandbox", e.id, "err", err)
		p.after = time.Now().Add(sleepsEvery)
		return func(bool) {}, nil
	}
	n.records.step("record in the bucket")
	r.Sleep, r.SleepAt = next.Sleep, next.SleepAt
	return func(saved bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if !saved {
			// The new one has to count no more: with what is told next, or, since it is
			// loose, before the guest runs.
			p.tell, p.litter = p.id != "", true
			return
		}
		p.litter = p.litter || p.id != ""
		p.id, p.at, p.tell, p.loose, p.unsure = r.Sleep, r.SleepAt, true, false, false
		n.kickSleeps()
	}, nil
}

func newSleepID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// sealSleep makes the record that another node wakes e from, nil without a key.
func (n *Node) sealSleep(ctx context.Context, e *entry, r *hibernateRecord, name string) ([]byte, error) {
	key, err := n.sandboxKey(ctx, e.id)
	if err != nil || key == nil {
		return nil, err
	}
	with, err := snapshot.DeriveKey(key, nil, sleepLabel)
	if err != nil {
		return nil, err
	}
	// What runs in it trusts the CA of its proxy, and its leases go on.
	if r.CA, err = e.proxy.CAState(); err != nil {
		return nil, err
	}
	r.Leases = e.leases.until
	b, err := n.bundleOf(ctx, e, r, proto.StateHibernated)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	return sealWith(with, sleepHeader, name, plain)
}

// ---- Before the guest runs ----

var (
	// errNobodySays: no gateway confirms that the sandbox is still this node's.
	errNobodySays = errors.New("the sandbox stays asleep: no gateway answers its node, try again")
	errForeign    = errors.New("node: the sandbox is another node's now")
	errSleepGone  = errors.New("node: the gateway has no such sandbox any more")
)

// awake makes sure that no other node takes e from the bucket, and that none has.
// After an error e sleeps as before, or is forgotten. Caller holds e.op.
func (n *Node) awake(ctx context.Context, e *entry, ends bool) error {
	p := &e.nap
	p.mu.Lock()
	id, at, told := p.id, p.at, !p.loose
	if id == "" && told {
		p.mu.Unlock()
		return nil
	}
	p.id, p.tell = "", false // the loop says nothing meanwhile
	p.mu.Unlock()

	err := n.clearSleep(ctx, e.id, p)
	if errors.Is(err, errSleepGone) && ends {
		err = nil
	}
	if err == nil {
		p.mu.Lock()
		p.loose, p.unsure = false, false
		all, last := p.litter || !told, p.n
		p.litter = false
		p.mu.Unlock()
		n.records.step("sleep cleared")
		// Not waited for: the row decides. It is for a database that comes back from a
		// backup, where this sleep counts again.
		go func() {
			if id != "" {
				n.dropSleep(e.id, p, func(ctx context.Context) error { return n.cfg.Snapshots.Delete(ctx, sleepKey(e.id, at, id)) })
			}
			if all {
				n.dropSleep(e.id, p, func(ctx context.Context) error { return n.deleteSleeps(ctx, e.id, last, "") })
			}
		}()
		return nil
	}
	if errors.Is(err, errForeign) {
		if ferr := n.forgetForeign(ctx, e, ""); ferr != nil {
			return ferr
		}
		return errMoving // the row says where it is
	}
	p.mu.Lock()
	p.id, p.at, p.tell = id, at, true
	p.mu.Unlock()
	n.kickSleeps()
	n.log.WarnContext(ctx, "a sandbox stays asleep", "sandbox", e.id, "err", err)
	if errors.Is(err, errMoving) {
		return err
	}
	return errNobodySays
}

// clearSleep returns nil once the row says that no other node may take the sandbox.
func (n *Node) clearSleep(ctx context.Context, id string, p *nap) error {
	ctx, cancel := context.WithTimeout(ctx, askKeyTimeout)
	defer cancel()
	for {
		p.mu.Lock()
		at := p.next()
		p.mu.Unlock()
		var got proto.SleepsAnswer
		err := n.askGateway(ctx, "/sleeps", proto.SleepsRequest{Sandboxes: map[string]proto.SleepReport{id: {N: at}}}, &got)
		switch behind, late := got.Behind[id]; {
		case unknownCall(err):
			// It can give the sandbox to nobody. A newer one beside it could, but not
			// without the record.
			return n.removeSleeps(ctx, id)
		case err == nil && late: // the clock of the node before was ahead
			p.mu.Lock()
			p.n = max(p.n, behind)
			p.mu.Unlock()
			continue
		case err == nil && slices.Contains(got.Foreign, id):
			return errForeign
		case err == nil && slices.Contains(got.Moving, id):
			return errMoving
		case err == nil && slices.Contains(got.Gone, id):
			return errSleepGone
		case err == nil:
			return nil
		case err == errNoGateway:
			return err
		}
		if !sleepCtx(ctx, awakeRetry) {
			return err
		}
	}
}

// removeSleeps deletes all records of a sandbox, and returns nil once none is left.
func (n *Node) removeSleeps(ctx context.Context, id string) error {
	if err := n.deleteSleeps(ctx, id, math.MaxInt64, ""); err != nil {
		return err
	}
	left, err := n.cfg.Snapshots.List(ctx, sleepPrefix(id))
	if err == nil && len(left) > 0 {
		err = errors.New("node: a record is still in the bucket")
	}
	return err
}

// deleteSleeps deletes the records with a number up to last, but for one.
func (n *Node) deleteSleeps(ctx context.Context, id string, last int64, but string) error {
	infos, err := n.cfg.Snapshots.List(ctx, sleepPrefix(id))
	if err != nil {
		return err
	}
	for _, in := range infos {
		if at, record, ok := parseSleepKey(id, in.Key); ok && at <= last && record != but {
			err = errors.Join(err, n.cfg.Snapshots.Delete(ctx, in.Key))
		}
	}
	return err
}

// dropSleep deletes records that count no more. What fails is tried again with the
// next report.
func (n *Node) dropSleep(id string, p *nap, do func(ctx context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), sleepPutTimeout)
	defer cancel()
	if err := do(ctx); err != nil && !errors.Is(err, snapshot.ErrNotFound) {
		p.mu.Lock()
		p.litter = true
		p.mu.Unlock()
		n.log.WarnContext(ctx, "an old record of a sandbox is still in the bucket", "sandbox", id, "err", err)
	}
}

// ---- The loop ----

// sleepLoop tells the gateway how the sandboxes sleep, and does what could not be
// done when they fell asleep.
func (n *Node) sleepLoop(ctx context.Context) {
	if !n.sharesSleeps() {
		return
	}
	t := time.NewTicker(sleepsEvery)
	defer t.Stop()
	for {
		if !n.moved() && !n.isClosing() && (n.cfg.From == nil || n.owned.Load()) {
			n.shareSleeping(ctx)
			n.tellSleeps(ctx)
			n.clearMarked(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-n.naps.kick:
		}
	}
}

// shareSleeping writes the records that the bucket doesn't have: of sandboxes that
// fell asleep while it did not answer, before their node kept any, or to move.
func (n *Node) shareSleeping(ctx context.Context) {
	for _, e := range n.entries() {
		if ctx.Err() != nil {
			return
		}
		if e.state.get() != proto.StateHibernated || n.moves.of(e.id) != nil || !e.op.TryLock() {
			continue
		}
		n.shareOne(ctx, e)
		e.op.Unlock()
	}
}

// shareOne needs e.op.
func (n *Node) shareOne(ctx context.Context, e *entry) {
	p := &e.nap
	p.mu.Lock()
	id, at, unsure, wait := p.id, p.at, p.unsure, time.Now().Before(p.after)
	p.mu.Unlock()
	if wait || !e.recorded || e.state.get() != proto.StateHibernated || n.moves.of(e.id) != nil {
		return
	}
	if unsure {
		_, err := n.cfg.Snapshots.Stat(ctx, sleepKey(e.id, at, id))
		if err != nil && !errors.Is(err, snapshot.ErrNotFound) {
			return // the next round asks again
		}
		p.mu.Lock()
		if p.unsure = false; err != nil {
			p.id, p.loose, id = "", true, ""
		}
		p.mu.Unlock()
	}
	if id != "" {
		return
	}
	if err := n.record(e, e.policy, e.spec); err != nil {
		n.log.WarnContext(ctx, "a sandbox that sleeps can't be woken by another node yet", "sandbox", e.id, "err", err)
	}
}

func (n *Node) tellSleeps(ctx context.Context) {
	all := n.entries()
	for len(all) > 0 && ctx.Err() == nil {
		said, sent := map[string]*entry{}, map[string]proto.SleepReport{}
		for len(all) > 0 && len(said) < proto.MaxSleeps {
			e := all[0]
			all = all[1:]
			if n.moves.of(e.id) != nil {
				continue
			}
			if p := &e.nap; p.mu.TryLock() { // one that is being written comes in the next round
				if p.tell && !p.unsure {
					said[e.id], sent[e.id] = e, proto.SleepReport{Sleep: p.id, N: p.next()}
				}
				p.mu.Unlock()
			}
		}
		if len(said) == 0 {
			continue
		}
		tctx, cancel := context.WithTimeout(ctx, tellTimeout)
		var got proto.SleepsAnswer
		err := n.askGateway(tctx, "/sleeps", proto.SleepsRequest{Sandboxes: sent}, &got)
		cancel()
		if err != nil {
			if !unknownCall(err) && ctx.Err() == nil {
				n.log.WarnContext(ctx, "the gateway doesn't know how sandboxes sleep, will tell it again", "sandboxes", len(said), "err", err)
			}
			return
		}
		for id, e := range said {
			n.told(ctx, e, sent[id], got)
		}
	}
}

// tellAllAgain has the loop say of each sleeping sandbox which record counts. The
// gateway asked this node to register again: its database may be one from a backup.
func (n *Node) tellAllAgain() {
	for _, e := range n.entries() {
		e.nap.mu.Lock()
		e.nap.tell = e.nap.tell || e.nap.id != ""
		e.nap.mu.Unlock()
	}
	n.kickSleeps()
}

// told is what the gateway answered to one report.
func (n *Node) told(ctx context.Context, e *entry, said proto.SleepReport, got proto.SleepsAnswer) {
	if n.moved() {
		return // the next process tells it
	}
	p := &e.nap
	if slices.Contains(got.Foreign, e.id) {
		// e was this node's until now, and what comes back later is another entry: so
		// this holds however late it is.
		if !e.op.TryLock() {
			return
		}
		defer e.op.Unlock()
		if n.moves.of(e.id) != nil || e.state.get() == proto.StateDestroyed {
			return // its settle says the same
		}
		if err := n.forgetForeign(ctx, e, ""); err != nil {
			n.log.WarnContext(ctx, "a sandbox that is another node's is still here", "sandbox", e.id, "err", err)
		}
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if at, late := got.Behind[e.id]; late {
		if p.n = max(p.n, at); p.tell {
			n.kickSleeps()
		}
		return
	}
	if p.n != said.N || slices.Contains(got.Moving, e.id) {
		return // there is more to tell
	}
	p.tell = false
	if slices.Contains(got.Gone, e.id) {
		return
	}
	n.records.step("sleep told")
	if said.Sleep == "" {
		p.loose = false
	}
	if p.litter {
		p.litter = false
		go n.dropSleep(e.id, p, func(ctx context.Context) error { return n.deleteSleeps(ctx, e.id, said.N, said.Sleep) })
	}
}

// ---- What is not this node's ----

// forgetForeign drops what this node has of a sandbox that another one took, or that
// was given up as lost. The bucket is left alone. Caller holds e.op.
func (n *Node) forgetForeign(ctx context.Context, e *entry, to string) error {
	if st := e.state.get(); st != proto.StateHibernated && st != proto.StateDestroyed {
		ctx, cancel := detach(ctx)
		defer cancel()
		if err := n.cfg.Runtime.Destroy(ctx, e.vm()); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return err
		}
	}
	if err := n.forgetMoved(e, &moveMark{To: to}); err != nil {
		return err
	}
	n.log.WarnContext(ctx, "a sandbox is another node's now, or was given up: forgotten here", "sandbox", e.id, "to", to)
	return nil
}

// MoveForget is the step "forget".
func (n *Node) MoveForget(ctx context.Context, id string, req proto.MoveForget) error {
	e, ok := n.get(id)
	if !ok {
		return nil
	}
	if n.moves.of(id) != nil {
		return moveBusy("the sandbox is in a move")
	}
	if err := e.stopRebuild(ctx); err != nil {
		return err
	}
	if err := e.lockSoon(ctx); err != nil {
		return moveBusy("the sandbox is busy")
	}
	defer e.op.Unlock()
	switch {
	case e.state.get() == proto.StateDestroyed:
		return nil
	case n.moved():
		return errMoved
	case n.isClosing():
		return errClosing
	case n.moves.of(id) != nil:
		return moveBusy("the sandbox is in a move")
	}
	return n.forgetForeign(ctx, e, req.To)
}

// clearMarked deletes the snapshots that a start found marked as not to be resumed,
// if they are still this node's: a node that was given up must not delete what
// another one has.
func (n *Node) clearMarked(ctx context.Context) {
	n.naps.mu.Lock()
	marked := n.naps.marked
	n.naps.marked = nil
	n.naps.mu.Unlock()
	var later []string
	for _, id := range marked {
		if _, here := n.get(id); here || n.moves.of(id) != nil || !n.records.names(id) {
			continue // the next snapshot takes its place, or it is gone
		}
		err := ctx.Err()
		if err == nil {
			err = n.clearSleep(ctx, id, &nap{})
		}
		switch {
		case errors.Is(err, errForeign):
			err = n.records.forgetMoved(id)
			n.dropKey(id)
		case err == nil, errors.Is(err, errSleepGone):
			// Nobody can take it from now on, or anybody has it.
			dctx, cancel := context.WithTimeout(ctx, loadTimeout)
			if err = n.DeleteSnapshotPrefix(dctx, sandboxSpace(id)); err == nil {
				err = n.records.forget(id)
			}
			cancel()
			n.dropKey(id)
		}
		if err != nil {
			later = append(later, id)
			if ctx.Err() == nil {
				n.log.WarnContext(ctx, "the snapshot of a lost sandbox is still in the bucket, will retry", "sandbox", id, "err", err)
			}
		}
	}
	n.naps.mu.Lock()
	defer n.naps.mu.Unlock()
	n.naps.marked = append(n.naps.marked, later...)
}

// ---- Taking one ----

// MoveTake takes a sandbox whose node is lost from the bucket. Nobody can use it
// before MoveSettle.
func (n *Node) MoveTake(ctx context.Context, id string, req proto.MoveTake) (*proto.MoveTaken, error) {
	if err := checkMove(id, req.MoveID); err != nil {
		return nil, err
	}
	if _, err := n.canMove(nil); err != nil {
		return nil, err
	}
	if !n.sharesSleeps() {
		return nil, unable("node %s has no bucket that it shares", n.cfg.ID)
	}
	var at int64
	err := n.comeIn(ctx, id, &moveMark{Move: req.MoveID, To: n.cfg.ID, In: true, State: proto.StateHibernated}, func() (*moveBundle, error) {
		key, err := n.sandboxKey(ctx, id)
		if err != nil {
			return nil, err
		}
		if key == nil {
			return nil, unable("node %s has no key for the sandbox", n.cfg.ID)
		}
		b, r, err := n.findSleep(ctx, id, key, req)
		if r != nil {
			at = r.SleepAt
		}
		return b, err
	})
	if err != nil {
		return nil, err
	}
	if e, ok := n.get(id); ok {
		e.nap.mu.Lock()
		at = max(at, e.nap.at)
		// The gateway goes on counting where the lost node was.
		e.nap.n = max(e.nap.n, req.N)
		e.nap.mu.Unlock()
	}
	return &proto.MoveTaken{SleptAt: time.UnixMicro(at).UTC()}, nil
}

// findSleep reads the record that the row says, unless there is a later one.
func (n *Node) findSleep(ctx context.Context, id string, key proto.SnapshotKey, req proto.MoveTake) (*moveBundle, *hibernateRecord, error) {
	with, err := snapshot.DeriveKey(key, nil, sleepLabel)
	if err != nil {
		return nil, nil, err
	}
	infos, err := n.cfg.Snapshots.List(ctx, sleepPrefix(id))
	if err != nil {
		return nil, nil, fmt.Errorf("node: take: snapshot store: %w", err)
	}
	type found struct {
		at          int64
		record, key string
	}
	var all []found
	for _, in := range infos {
		if at, record, ok := parseSleepKey(id, in.Key); ok {
			all = append(all, found{at, record, in.Key})
		}
	}
	slices.SortFunc(all, func(a, b found) int { return strings.Compare(b.key, a.key) }) // the latest first
	for _, f := range all {
		reported := f.record == req.Sleep && req.Sleep != ""
		if !reported && f.at <= req.N {
			continue // the sandbox ran after it, or slept again
		}
		b, r, err := n.openSleep(ctx, id, with, f.key)
		if errors.Is(err, errBadSleep) {
			// Whoever can write to the bucket could put it there. It must not hide the
			// one that counts.
			n.log.ErrorContext(ctx, "a record in the bucket is not one of this sandbox: left out", "sandbox", id, "key", f.key)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if !reported && !req.Unreported {
			return nil, nil, &moveError{proto.CodeSleepUnreported, "the bucket has a later record of the sandbox than its node could report"}
		}
		return b, r, nil
	}
	return nil, nil, &moveError{proto.CodeSleepMissing, "the bucket has no record of the sandbox that may be taken"}
}

var errBadSleep = errors.New("node: not a record of this sandbox")

func (n *Node) openSleep(ctx context.Context, id string, with []byte, key string) (*moveBundle, *hibernateRecord, error) {
	rc, err := n.cfg.Snapshots.Get(ctx, key)
	if err != nil {
		return nil, nil, fmt.Errorf("node: take: snapshot store: %w", err)
	}
	defer rc.Close()
	sealed, err := io.ReadAll(io.LimitReader(rc, maxMoveBody))
	if err != nil {
		return nil, nil, fmt.Errorf("node: take: snapshot store: %w", err)
	}
	plain, err := unsealWith(with, sleepHeader, key, sealed)
	if err != nil {
		return nil, nil, errBadSleep
	}
	var b moveBundle
	if json.Unmarshal(plain, &b) != nil || b.Needs == nil {
		return nil, nil, errBadSleep
	}
	r, err := parseRecord(id, b.Record)
	if err != nil {
		return nil, nil, unable("node %s can't use the record of the sandbox: %s", n.cfg.ID, err)
	}
	return &b, r, nil
}

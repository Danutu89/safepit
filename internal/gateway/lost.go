package gateway

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// lostRetention is how long the record of a lost sandbox stays readable before
// the reaper removes it, unless the sandbox expires earlier.
const lostRetention = 24 * time.Hour

// heldCheckTimeout bounds one checkHeld, the wait for the node's first tunnel
// after a register included.
const heldCheckTimeout = 30 * time.Second

// lostError answers any use of a lost sandbox other than reading its record
// and deleting it.
func lostError(sb store.Sandbox) error {
	reason := sb.StateReason
	if reason == "" {
		reason = "its node restarted without it"
	}
	return &apiError{code: http.StatusGone, msg: "sandbox " + sb.ID + " was lost: " + reason}
}

// maxReason is how much of a node's reason is kept, in characters.
const maxReason = 200

// cleanReason is a node's reason as it may be stored and shown: one short
// printable line.
func cleanReason(reason string) string {
	r := []rune(strings.Map(func(c rune) rune {
		if !unicode.IsPrint(c) || c == unicode.ReplacementChar {
			return -1
		}
		return c
	}, reason))
	return strings.TrimSpace(string(r[:min(len(r), maxReason)]))
}

func lostTooLong(sb store.Sandbox, now time.Time) bool {
	return sb.State == proto.StateLost && now.Sub(sb.UpdatedAt) > lostRetention
}

// canBeLost reports whether sb is in a state its node must know about. A
// create or fork still in progress may not have reached the node yet.
func canBeLost(sb store.Sandbox) bool {
	switch sb.State {
	case proto.StateRunning, proto.StatePaused, proto.StateHibernated:
		return true
	}
	return false
}

// nodeReported compares, in the background, the sandboxes a node says it holds
// with the records, which of them sleep too, and their states with what it told
// (checkTold). reported is
// nil when the node is too old to say, which says nothing about its sandboxes.
// One check runs per node; a report that
// comes meanwhile is dropped, the next heartbeat brings another.
func (s *Server) nodeReported(nodeID string, reported *[]string, tells bool, states, moves map[string]string) {
	if reported == nil {
		return
	}
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	if s.heldChecks[nodeID] {
		return
	}
	s.heldChecks[nodeID] = true
	go func() {
		defer func() {
			s.heldMu.Lock()
			defer s.heldMu.Unlock()
			delete(s.heldChecks, nodeID)
		}()
		ctx, cancel := context.WithTimeout(s.baseCtx, heldCheckTimeout)
		defer cancel()
		if err := s.checkHeld(ctx, nodeID, *reported, moves); err != nil && s.baseCtx.Err() == nil {
			s.log.WarnContext(ctx, "could not check which sandboxes the node still holds, will retry", "node", nodeID, "err", err)
			return
		}
		if err := s.cfg.Store.NoteStates(ctx, nodeID, states); err != nil && s.baseCtx.Err() == nil {
			s.log.WarnContext(ctx, "which sandboxes of the node sleep is not recorded, will retry", "node", nodeID, "err", err)
		}
		if err := s.checkTold(ctx, nodeID, tells, states); err != nil && s.baseCtx.Err() == nil {
			s.log.WarnContext(ctx, "could not check whether the node told all that its sandboxes did, will retry", "node", nodeID, "err", err)
		}
		if err := s.checkRuns(ctx, nodeID); err != nil && s.baseCtx.Err() == nil {
			s.log.WarnContext(ctx, "could not check how the commands of the sandboxes go, will retry", "node", nodeID, "err", err)
		}
	}()
}

// checkHeld marks as lost the sandboxes recorded on nodeID that the node does
// not hold. The report only says whether there is something to check: it may be
// older than a create, a fork or a restore that has finished since, on any
// replica. So the records are read first and the node is asked again after: a
// record leaves "creating" only once the node has the sandbox, so one that was
// live and is missing from the later answer is really gone, unless a destroy
// is under way (see destroyMark). Those in moves are on their way to or from the
// node. If the node cannot answer, nothing changes.
func (s *Server) checkHeld(ctx context.Context, nodeID string, reported []string, moves map[string]string) error {
	list, err := s.cfg.Store.ListNodeSandboxes(ctx, nodeID)
	if err != nil {
		return err
	}
	inReport := idSet(reported)
	known := map[string]bool{}
	var missing []store.Sandbox
	var given []string // up, and here all the same
	var bare []string
	for _, sb := range list {
		known[sb.ID] = true
		if canBeLost(sb) && !inReport[sb.ID] {
			if sb.Sleep != "" {
				// The node came back without its data. What sleeps in the bucket is not
				// lost: a person decides who gets it (AskLost).
				bare = append(bare, sb.ID)
				continue
			}
			missing = append(missing, sb)
		}
		if sb.State == proto.StateLost && sb.StateReason == nodeGivenUp && inReport[sb.ID] {
			given = append(given, sb.ID)
		}
	}
	var unknown []string
	for _, id := range reported {
		if !known[id] && moves[id] == "" {
			unknown = append(unknown, id)
		}
	}
	s.logHeld("asleep "+nodeID, nodeID, bare, "a sandbox sleeps in the bucket and its node doesn't have it: sp node lost gives it to another")
	if len(missing) == 0 && len(unknown) == 0 && len(given) == 0 {
		s.logUnknown(nodeID, nil)
		return nil
	}

	nc, err := s.resolveNode(ctx, nodeID)
	if err != nil {
		return err
	}
	var answer proto.HeldSandboxes
	if err := nc.do(ctx, http.MethodGet, "/internal/v1/held", nil, &answer); err != nil {
		return err
	}
	if answer.SandboxIDs == nil {
		return errors.New("the node's answer has no sandbox list")
	}
	held := idSet(*answer.SandboxIDs)

	// A record is written before its sandbox starts and removed after it is
	// gone, so an id held before and after that has none is nobody's.
	var orphans []string
	for _, id := range unknown {
		if held[id] {
			orphans = append(orphans, id)
		}
	}
	left := s.forgetForeign(ctx, nc, append(given, orphans...))
	s.logUnknown(nodeID, slices.DeleteFunc(left, func(id string) bool { return known[id] }))

	gone := slices.DeleteFunc(missing, func(sb store.Sandbox) bool { return held[sb.ID] })
	return s.markAllLost(ctx, nodeID, gone, answer.Ended)
}

// lostAtOnce is how many sandboxes a gateway marks as lost at a time, of all
// nodes together. Each takes several trips to the store, one after the other,
// and leaves most of the connections (store.pgMaxConns) to requests.
const lostAtOnce = 8

// lostPlacesOf is lostAtOnce, or 1 for a store where more would only make
// requests wait.
func lostPlacesOf(st store.Store) int {
	if one, ok := st.(interface{ SingleConn() bool }); ok && one.SingleConn() {
		return 1
	}
	return lostAtOnce
}

// markAllLost marks those of gone as lost, with the reasons that their node has.
// After an error it begins no more, and ends what it began.
func (s *Server) markAllLost(ctx context.Context, nodeID string, gone []store.Sandbox, reasons map[string]string) error {
	var wg sync.WaitGroup
	errs := make(chan error, len(gone))
	for _, sb := range gone {
		s.lostPlaces <- struct{}{} // whoever has one leaves it: ctx ends its calls
		if len(errs) > 0 {
			<-s.lostPlaces
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-s.lostPlaces }()
			reason := cleanReason(reasons[sb.ID])
			marked, err := s.markLost(ctx, sb, reason)
			if err != nil {
				errs <- err
			} else if marked {
				s.log.WarnContext(ctx, "sandbox lost: its node no longer has it", "sandbox", sb.ID, "node", nodeID, "state", sb.State, "reason", reason)
			}
		}()
	}
	wg.Wait()
	select {
	case err := <-errs:
		return err
	default:
		return nil
	}
}

// markLost marks sb as lost, unless some replica is destroying it.
func (s *Server) markLost(ctx context.Context, sb store.Sandbox, reason string) (bool, error) {
	if leases, ok := s.cfg.Store.(store.LeaseStore); ok {
		mark := destroyMark(sb.ID)
		free, err := leases.AcquireLease(ctx, mark, markLost, heldCheckTimeout, time.Now())
		if err != nil || !free {
			return false, err
		}
		defer leases.ReleaseLease(context.WithoutCancel(ctx), mark, markLost)
	}
	return s.markLostHeld(ctx, sb, reason)
}

// markLostHeld is markLost for who holds the sandbox already.
func (s *Server) markLostHeld(ctx context.Context, sb store.Sandbox, reason string) (bool, error) {
	// It may have moved since it was read, or be about to: while this has the
	// mark, no move goes on.
	if cur, err := s.cfg.Store.GetSandbox(ctx, sb.ID); errors.Is(err, store.ErrNotFound) {
		return false, nil
	} else if err != nil || cur.NodeID != sb.NodeID || cur.MoveID != "" {
		return false, err
	}
	ne := newEvent(ctx, proto.EventSandboxLost, reason)
	marked, err := s.cfg.Store.MarkSandboxLost(ctx, sb.ID, reason, aboutSandbox(sb, ne))
	if marked {
		s.cfg.Metrics.Lost(reason)
		s.usage(ctx, sb, "lost")
		s.ended(ctx, sb, ne)
		sb.State, sb.StateReason = proto.StateLost, reason
		s.runLost(ctx, sb)
	}
	return marked, err
}

// logUnknown logs, once each, the sandboxes a node holds without a record.
// They are left alone: the operator decides.
func (s *Server) logUnknown(nodeID string, ids []string) {
	s.logHeld(nodeID, nodeID, ids, "the node holds a sandbox the gateway has no record of")
}

// logHeld logs msg once for each of ids, as long as they are told under key.
func (s *Server) logHeld(key, nodeID string, ids []string, msg string) {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	before := s.heldUnknown[key]
	if len(ids) == 0 {
		delete(s.heldUnknown, key)
		return
	}
	for _, id := range ids {
		if !before[id] {
			s.log.Warn(msg, "node", nodeID, "sandbox", id)
		}
	}
	s.heldUnknown[key] = idSet(ids)
}

func idSet(ids []string) map[string]bool {
	m := make(map[string]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

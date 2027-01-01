package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

const (
	defaultEventRetention = 30 * 24 * time.Hour
	// eventPoll is how often a request that waits for events looks for some:
	// another replica may have written them.
	eventPoll = 500 * time.Millisecond
)

// eventsOn tells whether events are recorded. A gateway that learns it late
// misses only what nodes tell meanwhile, which checkTold makes up for: with the
// other changes the store decides.
func (s *Server) eventsOn(ctx context.Context) bool {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	if s.eventsSeen || time.Since(s.eventsAsked) < hooksFor {
		return s.eventsSeen
	}
	on, err := s.cfg.Store.EventsOn(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "events: the store does not say whether they are recorded", "err", err)
		}
		return false
	}
	s.eventsSeen, s.eventsAsked = on, time.Now()
	return on
}

// eventState is what eventsOn and checkTold remember.
type eventState struct {
	eventsMu    sync.Mutex
	eventsSeen  bool // for good: admin tokens are revoked, not deleted
	eventsAsked time.Time

	// missed has, by node and sandbox, what checkTold saw the last time of the
	// nodes that can't say whether they have more to tell.
	missedMu sync.Mutex
	missed   map[string]map[string]missedState
}

type missedState struct {
	state string
	told  int64
}

func actorIn(ctx context.Context) string {
	c, _ := ctx.Value(callerKey).(caller)
	return c.actor
}

// newEvent is something that happens now, by who is behind ctx.
func newEvent(ctx context.Context, typ, reason string) proto.NodeEvent {
	return proto.NodeEvent{ID: newID("evt_"), Type: typ, Reason: reason, At: time.Now().UTC(), Actor: actorIn(ctx)}
}

// aboutSandbox is ne in the stream of all owners.
func aboutSandbox(sb store.Sandbox, ne proto.NodeEvent) store.Event {
	return streamed(sb.OwnerID, ne, proto.AdminEventData{EventData: sandboxData(sb, ne), KeyID: sb.APIKeyID, Actor: ne.Actor})
}

func sandboxData(sb store.Sandbox, ne proto.NodeEvent) proto.EventData {
	return proto.EventData{SandboxID: sb.ID, Template: sb.TemplateID, ParentID: sb.ParentID, State: stateAfter(ne.Type), Reason: ne.Reason, Metadata: sb.Metadata, Run: ne.Run, CPULimit: ne.CPULimit, Size: ne.Size}
}

func aboutAccess(ne proto.NodeEvent, ar store.AccessRequest) store.Event {
	info := accessInfo(ar)
	return streamed(ar.OwnerID, ne, proto.AdminEventData{Actor: ne.Actor, Access: &info})
}

func streamed(owner string, ne proto.NodeEvent, data proto.AdminEventData) store.Event {
	b, err := json.Marshal(data)
	if err != nil {
		panic(err) // strings, numbers and times
	}
	return store.Event{ID: ne.ID, Type: ne.Type, OwnerID: owner, SandboxID: data.SandboxID, State: data.State, At: ne.At, Data: string(b)}
}

// snapshotEvent is an event of a snapshot. Its make goes with the store's write,
// and its tell after that.
type snapshotEvent struct {
	s     *Server
	typ   string // "": ready or failed, as the snapshot is
	ne    proto.NodeEvent
	wrote store.Snapshot
}

func (s *Server) snapshotEvent(ctx context.Context, typ string) *snapshotEvent {
	return &snapshotEvent{s: s, typ: typ, ne: newEvent(ctx, "", "")}
}

func (d *snapshotEvent) make(sn store.Snapshot) store.Event {
	switch {
	case d.typ != "":
		d.ne.Type = d.typ
	case sn.State == proto.SnapshotReady:
		d.ne.Type = proto.EventSnapshotReady
	default:
		d.ne.Type = proto.EventSnapshotFailed
	}
	d.wrote = sn
	return streamed(sn.OwnerID, d.ne, proto.AdminEventData{EventData: snapshotData(sn), Actor: d.ne.Actor})
}

func snapshotData(sn store.Snapshot) proto.EventData {
	info := snapshotToProto(sn)
	return proto.EventData{Snapshot: &info}
}

// tell tells the webhooks what was written.
func (d *snapshotEvent) tell(ctx context.Context) {
	sn := d.wrote
	d.s.toHooks(ctx, proto.Event{ID: d.ne.ID, Type: d.ne.Type, Timestamp: d.ne.At, Data: snapshotData(sn)}, sn.OwnerID, sn.APIKeyID, "snapshot/"+sn.ID)
}

// ---- GET /admin/v1/events ----

func eventQuery(v url.Values) (q store.EventQuery, now bool, wait time.Duration, err error) {
	q = store.EventQuery{After: -1, OwnerID: v.Get("owner"), Types: v["type"], Limit: defaultPage}
	if v.Has("after") {
		if now = v.Get("after") == "now"; !now {
			if q.After, err = strconv.ParseInt(v.Get("after"), 10, 64); err != nil || q.After < 0 {
				return q, now, 0, badBody("after must be now, or the cursor of an earlier answer")
			}
		}
	}
	if l := v.Get("limit"); l != "" {
		if q.Limit, err = strconv.Atoi(l); err != nil || q.Limit < 1 || q.Limit > maxPage {
			return q, now, 0, badBody("limit must be from 1 to %d", maxPage)
		}
	}
	if w := v.Get("wait_sec"); w != "" {
		n, err := strconv.Atoi(w)
		if err != nil || n < 0 || n > proto.MaxEventWait {
			return q, now, 0, badBody("wait_sec must be from 0 to %d", proto.MaxEventWait)
		}
		wait = time.Duration(n) * time.Second
	}
	if v.Has("owner") && !okOwner(q.OwnerID) {
		return q, now, 0, badBody("owner must be an owner id")
	}
	for _, t := range q.Types {
		if !slices.Contains(proto.AdminEventTypes, t) {
			return q, now, 0, badBody("unknown type %q; there are %s", t, strings.Join(proto.AdminEventTypes, ", "))
		}
	}
	return q, now, wait, nil
}

func (s *Server) handleAdminEvents(w http.ResponseWriter, r *http.Request) {
	page, err := s.adminEvents(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	out := proto.EventPage{Events: []proto.AdminEvent{}, Cursor: strconv.FormatInt(page.Cursor, 10), More: page.More}
	for _, ev := range page.Events {
		e := proto.AdminEvent{ID: ev.ID, Cursor: strconv.FormatInt(ev.Cursor, 10), Type: ev.Type, OwnerID: ev.OwnerID, Timestamp: ev.At}
		if err := json.Unmarshal([]byte(ev.Data), &e.Data); err != nil {
			s.writeErr(w, r, err)
			return
		}
		out.Events = append(out.Events, e)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminEvents(r *http.Request) (store.EventPage, error) {
	ctx := r.Context()
	q, now, wait, err := eventQuery(r.URL.Query())
	if err != nil {
		return store.EventPage{}, err
	}
	if now {
		if q.After, err = s.cfg.Store.LastEvent(ctx); err != nil {
			return store.EventPage{}, s.storeErr(err)
		}
	}
	end := time.NewTimer(wait)
	defer end.Stop()
	look := time.NewTicker(eventPoll)
	defer look.Stop()
	for {
		page, err := s.cfg.Store.ListEvents(ctx, q)
		if errors.Is(err, store.ErrCursorExpired) {
			return page, &apiError{code: http.StatusGone, kind: proto.CodeCursorExpired,
				msg: "events after this cursor are not kept any more: begin again without after, and read the state of what you follow"}
		}
		if err != nil {
			return page, s.storeErr(err)
		}
		if len(page.Events) > 0 || wait == 0 {
			return page, nil
		}
		q.After = page.Cursor // what the filters left out needs no second look
		select {
		case <-end.C:
			return page, nil
		case <-s.loopCtx.Done():
			return page, nil
		case <-ctx.Done():
			return page, ctx.Err()
		case <-look.C:
		}
	}
}

// ---- what nodes could not tell ----

// checkTold compares the states that a node says its sandboxes have with the
// last ones in the stream, and adds an event for each that is another one: a
// node may lose what it has to tell. states come with a heartbeat, nil when the
// node still has something to tell. A node that is too old for them is asked,
// and believed the second time, when what it had to tell is here.
func (s *Server) checkTold(ctx context.Context, nodeID string, tells bool, states map[string]string) error {
	if tells && states == nil || !s.eventsOn(ctx) {
		return nil
	}
	list, err := s.cfg.Store.ListNodeSandboxes(ctx, nodeID)
	if err != nil {
		return err
	}
	differs := func(sb store.Sandbox, state string) bool {
		return canBeLost(sb) && eventOf(state) != "" && state != sb.ToldState
	}
	if tells && !slices.ContainsFunc(list, func(sb store.Sandbox) bool { return differs(sb, states[sb.ID]) }) {
		return nil
	}
	// The records were read first: whatever the node told since then changed
	// them, and AddMissedEvent sees that.
	nc, err := s.resolveNode(ctx, nodeID)
	if err != nil {
		return err
	}
	if tells {
		var held proto.HeldSandboxes
		if err := nc.do(ctx, http.MethodGet, "/internal/v1/held", nil, &held); err != nil {
			return err
		}
		states = held.States
	} else {
		var held []proto.NodeSandbox
		if err := nc.do(ctx, http.MethodGet, "/internal/v1/sandboxes", nil, &held); err != nil {
			return err
		}
		states = map[string]string{}
		for _, ns := range held {
			states[ns.ID] = ns.State
		}
	}
	before, seen := s.missedOf(nodeID), map[string]missedState{}
	for _, sb := range list {
		state := states[sb.ID]
		if !differs(sb, state) {
			continue
		}
		if now := (missedState{state, sb.ToldAt}); !tells && before[sb.ID] != now {
			seen[sb.ID] = now
			continue
		}
		ne := proto.NodeEvent{ID: newID("evt_"), Type: eventOf(state), At: time.Now().UTC()}
		ev := streamed(sb.OwnerID, ne, proto.AdminEventData{EventData: sandboxData(sb, ne), KeyID: sb.APIKeyID, Reconciled: true})
		added, err := s.cfg.Store.AddMissedEvent(ctx, sb, ev)
		if err != nil {
			return err
		}
		if added {
			s.log.InfoContext(ctx, "events: added one that the node did not tell", "sandbox", sb.ID, "node", nodeID, "before", cmp.Or(sb.ToldState, "unknown"), "state", state)
		}
	}
	s.missedMu.Lock()
	defer s.missedMu.Unlock()
	s.missed[nodeID] = seen
	return nil
}

func (s *Server) missedOf(nodeID string) map[string]missedState {
	s.missedMu.Lock()
	defer s.missedMu.Unlock()
	return s.missed[nodeID]
}

// eventOf is the event after which a sandbox has this state, "" when a node has
// none for it.
func eventOf(state string) string {
	switch state {
	case proto.StateRunning:
		return proto.EventSandboxStarted
	case proto.StatePaused:
		return proto.EventSandboxPaused
	case proto.StateHibernated:
		return proto.EventSandboxStopped
	case proto.StateError:
		return proto.EventSandboxError
	}
	return ""
}

// pruneEventsSoon deletes the events past EventRetention, as pruneHistorySoon.
func (s *Server) pruneEventsSoon(ctx context.Context, now time.Time) {
	if now.Sub(s.eventsPrunedAt) < pruneHistoryEvery || !s.pruningEvents.CompareAndSwap(false, true) {
		return
	}
	s.eventsPrunedAt = now
	go func() {
		defer s.pruningEvents.Store(false)
		n, err := s.cfg.Store.PruneEvents(ctx, now.Add(-s.cfg.EventRetention))
		if n > 0 {
			s.log.InfoContext(ctx, "events: deleted what is past --event-retention", "events", n)
		}
		if err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "events: could not delete everything past --event-retention, will retry", "err", err)
		}
	}()
}

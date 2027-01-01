package gateway

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Webhooks tell an owner what happens to sandboxes. This file has the API and
// what makes the events; webhook_delivery.go sends them.

const (
	// maxWebhooks is how many one owner may have.
	maxWebhooks = 20
	// prevSecretFor is how long the secret from before a rotation still signs.
	prevSecretFor = 24 * time.Hour
	// maxWebhookText bounds the URL and the description of a webhook.
	maxWebhookText = 2048
	// webhookSecretPrefix is what Standard Webhooks puts before a secret.
	webhookSecretPrefix = "whsec_"
)

// webhookKeyLabel keeps this key apart from the others made from the same
// secret.
const webhookKeyLabel = "sp webhook secrets encryption v1"

// ---- API ----

func (s *Server) webhookRoutes() {
	m := s.mux
	m.Handle("POST /v1/webhooks", s.authed(s.handleCreateWebhook))
	m.Handle("GET /v1/webhooks", s.authed(s.handleListWebhooks))
	m.Handle("GET /v1/webhooks/{id}", s.authed(s.onWebhook(func(_ *http.Request, h store.Webhook) (any, int, error) {
		return webhookProto(h), http.StatusOK, nil
	})))
	m.Handle("PATCH /v1/webhooks/{id}", s.authed(s.handleUpdateWebhook))
	m.Handle("DELETE /v1/webhooks/{id}", s.authed(s.onWebhook(func(r *http.Request, h store.Webhook) (any, int, error) {
		defer s.hooks.forget()
		return nil, http.StatusNoContent, s.cfg.Store.DeleteWebhook(r.Context(), h.ID)
	})))
	m.Handle("POST /v1/webhooks/{id}/rotate", s.authed(s.onWebhook(s.rotateWebhook)))
	m.Handle("POST /v1/webhooks/{id}/test", s.authed(s.onWebhook(s.testWebhook)))
	m.Handle("GET /v1/webhooks/{id}/deliveries", s.authed(s.handleListDeliveries))
	m.Handle("POST /v1/webhooks/{id}/deliveries/{did}/retry", s.authed(s.onWebhook(s.retryDelivery)))
	m.HandleFunc("POST /internal/v1/nodes/{id}/events", s.handleNodeEvents)
}

// mayUseHook is mayUse for webhooks: a key with a policy sees only those it
// made.
func (c caller) mayUseHook(h store.Webhook) bool {
	return h.OwnerID == c.owner && (c.policy == nil || h.KeyID == c.keyID)
}

// ownWebhook is the webhook in the path.
func (s *Server) ownWebhook(r *http.Request) (store.Webhook, error) {
	none := &apiError{code: http.StatusNotFound, msg: "webhook not found"}
	id := r.PathValue("id")
	if !storableText(id) {
		return store.Webhook{}, none
	}
	h, err := s.cfg.Store.GetWebhook(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return h, s.storeErr(err)
	}
	if err != nil || !callerOf(r).mayUseHook(h) {
		return h, none
	}
	return h, nil
}

// onWebhook answers with what do makes of the webhook in the path.
func (s *Server) onWebhook(do func(*http.Request, store.Webhook) (any, int, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h, err := s.ownWebhook(r)
		var out any
		var code int
		if err == nil {
			out, code, err = do(r, h)
		}
		switch {
		case err != nil:
			s.writeErr(w, r, err)
		case out == nil:
			w.WriteHeader(code)
		default:
			writeJSON(w, code, out)
		}
	}
}

func webhookProto(h store.Webhook) proto.Webhook {
	out := proto.Webhook{ID: h.ID, URL: h.URL, Events: []string{}, Description: h.Description, Disabled: h.Disabled, CreatedAt: h.CreatedAt, UpdatedAt: h.UpdatedAt}
	if h.Events != "" {
		out.Events = strings.Split(h.Events, ",")
	}
	if h.PrevUntil != nil && time.Now().Before(*h.PrevUntil) {
		out.PreviousSecretExpiresAt = h.PrevUntil
	}
	return out
}

// checkWebhook refuses a webhook that nothing could or should be sent to. A
// name is resolved only when something is sent, and its address checked then.
func (s *Server) checkWebhook(h store.Webhook, events []string) error {
	bad := func(format string, args ...any) error {
		return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf(format, args...)}
	}
	if !storableText(h.URL, h.Description) || len(h.URL) > maxWebhookText || len(h.Description) > maxWebhookText {
		return bad("url and description must be text of at most %d bytes", maxWebhookText)
	}
	for _, e := range events {
		if !slices.Contains(proto.WebhookEvents, e) {
			return bad("unknown event %q; there are %s", e, strings.Join(proto.WebhookEvents, ", "))
		}
	}
	u, err := url.Parse(h.URL)
	if err != nil || u.Hostname() == "" {
		return bad("url must be an absolute https URL")
	}
	if u.Scheme != "https" && !(s.cfg.WebhooksAnywhere && u.Scheme == "http") {
		return bad("url must begin with https://")
	}
	if u.User != nil {
		return bad("url can't have a user or a password in it; check the signature instead")
	}
	if u.Fragment != "" {
		return bad("url can't have a fragment")
	}
	if s.cfg.WebhooksAnywhere {
		return nil
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	addr, err := netip.ParseAddr(host)
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || err == nil && egress.IsPrivate(addr) {
		return bad("url must lead to a public address")
	}
	return nil
}

// newWebhookSecret returns a secret as the owner gets it, and sealed.
func (s *Server) newWebhookSecret() (plain, sealed string, err error) {
	b := make([]byte, 32)
	rand.Read(b)
	plain = webhookSecretPrefix + base64.StdEncoding.EncodeToString(b)
	sealed, err = cluster.Encrypt(s.webhookKey, plain)
	return plain, sealed, err
}

func (s *Server) handleCreateWebhook(w http.ResponseWriter, r *http.Request) {
	var req proto.CreateWebhookRequest
	if err := decodeBody(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	c, now := callerOf(r), time.Now().UTC()
	h := store.Webhook{ID: newID("wh"), OwnerID: c.owner, URL: req.URL, Description: req.Description, Disabled: req.Disabled, CreatedAt: now, UpdatedAt: now}
	if c.policy != nil {
		h.KeyID = c.keyID
	}
	plain, err := "", s.checkWebhook(h, req.Events)
	if err == nil {
		h.Events = joinEvents(req.Events)
		plain, h.Secret, err = s.newWebhookSecret()
	}
	if err == nil {
		err = s.cfg.Store.CreateWebhook(r.Context(), h, maxWebhooks)
	}
	if errors.Is(err, store.ErrQuotaExceeded) {
		err = &apiError{code: http.StatusConflict, msg: fmt.Sprintf("there are %d webhooks already: delete one first", maxWebhooks)}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.hooks.forget()
	out := webhookProto(h)
	out.Secret = plain
	writeJSON(w, http.StatusCreated, out)
}

// joinEvents is the form in which the store keeps a choice of events.
func joinEvents(events []string) string {
	events = slices.Clone(events)
	slices.Sort(events)
	return strings.Join(slices.Compact(events), ",")
}

func (s *Server) handleListWebhooks(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	list, err := s.cfg.Store.ListWebhooks(r.Context(), c.owner)
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	out := []proto.Webhook{}
	for _, h := range list {
		if c.mayUseHook(h) {
			out = append(out, webhookProto(h))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUpdateWebhook(w http.ResponseWriter, r *http.Request) {
	// Two changes at once to different fields both stay.
	defer s.hookLocks.lock(r.PathValue("id"))()
	s.onWebhook(func(r *http.Request, h store.Webhook) (any, int, error) {
		var req proto.UpdateWebhookRequest
		if err := decodeBody(r, &req); err != nil {
			return nil, 0, err
		}
		if req.URL != nil {
			h.URL = *req.URL
		}
		if req.Description != nil {
			h.Description = *req.Description
		}
		if req.Disabled != nil {
			h.Disabled = *req.Disabled
		}
		var events []string
		if req.Events != nil {
			events = *req.Events
			h.Events = joinEvents(events)
		}
		if err := s.checkWebhook(h, events); err != nil {
			return nil, 0, err
		}
		h.UpdatedAt = time.Now().UTC()
		if err := s.cfg.Store.UpdateWebhook(r.Context(), h); err != nil {
			return nil, 0, err
		}
		s.hooks.forget()
		s.kickWebhooks() // what waited while it was disabled
		return webhookProto(h), http.StatusOK, nil
	})(w, r)
}

func (s *Server) rotateWebhook(r *http.Request, h store.Webhook) (any, int, error) {
	plain, sealed, err := s.newWebhookSecret()
	if err != nil {
		return nil, 0, err
	}
	now := time.Now().UTC()
	until := now.Add(prevSecretFor)
	if err := s.cfg.Store.RotateWebhook(r.Context(), h.ID, sealed, until, now); err != nil {
		return nil, 0, err
	}
	h.PrevUntil, h.UpdatedAt = &until, now
	out := webhookProto(h)
	out.Secret = plain
	return out, http.StatusOK, nil
}

func (s *Server) testWebhook(r *http.Request, h store.Webhook) (any, int, error) {
	if h.Disabled {
		return nil, 0, &apiError{code: http.StatusConflict, msg: "the webhook is disabled"}
	}
	ev := proto.Event{ID: newID("evt_"), Type: proto.EventWebhookTest, Timestamp: time.Now().UTC(), Data: proto.EventData{WebhookID: h.ID}}
	d, err := newDelivery(h, ev, "test/"+ev.ID) // it waits for no other one
	if err == nil {
		err = s.cfg.Store.AddDeliveries(r.Context(), []store.Delivery{d})
	}
	if err != nil {
		return nil, 0, err
	}
	s.kickWebhooks()
	return deliveryProto(d), http.StatusAccepted, nil
}

func deliveryProto(d store.Delivery) proto.WebhookDelivery {
	out := proto.WebhookDelivery{ID: d.ID, EventID: d.EventID, Type: d.EventType, SandboxID: d.SandboxID, State: d.State, Attempts: d.Attempts,
		Status: d.Status, Error: d.Error, CreatedAt: d.CreatedAt, DoneAt: d.DoneAt, Payload: json.RawMessage(d.Payload)}
	if d.State == store.DeliveryPending {
		out.NextAttemptAt = &d.NextAttempt
	}
	return out
}

func (s *Server) handleListDeliveries(w http.ResponseWriter, r *http.Request) {
	s.onWebhook(func(r *http.Request, h store.Webhook) (any, int, error) {
		q := r.URL.Query()
		limit, before := defaultPage, int64(0)
		var err error
		if v := q.Get("limit"); v != "" {
			if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > maxPage {
				return nil, 0, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("limit must be from 1 to %d", maxPage)}
			}
		}
		if v := q.Get("cursor"); v != "" {
			if before, err = strconv.ParseInt(v, 10, 64); err != nil || before < 1 {
				return nil, 0, &apiError{code: http.StatusBadRequest, msg: "cursor must be the " + proto.HeaderNextCursor + " of an earlier answer"}
			}
		}
		list, err := s.cfg.Store.ListDeliveries(r.Context(), h.ID, before, limit+1)
		if err != nil {
			return nil, 0, s.storeErr(err)
		}
		if len(list) > limit {
			list = list[:limit]
			w.Header().Set(proto.HeaderNextCursor, strconv.FormatInt(list[limit-1].Seq, 10))
		}
		out := []proto.WebhookDelivery{}
		for _, d := range list {
			out = append(out, deliveryProto(d))
		}
		return out, http.StatusOK, nil
	})(w, r)
}

func (s *Server) retryDelivery(r *http.Request, h store.Webhook) (any, int, error) {
	did := r.PathValue("did")
	err := store.ErrNotFound
	if storableText(did) {
		err = s.cfg.Store.RetryDelivery(r.Context(), h.ID, did, time.Now().UTC())
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, 0, &apiError{code: http.StatusNotFound, msg: "delivery not found"}
	case errors.Is(err, store.ErrConflict):
		return nil, 0, &apiError{code: http.StatusConflict, msg: "the delivery is still on its way"}
	case err != nil:
		return nil, 0, s.storeErr(err)
	}
	s.kickWebhooks()
	d, err := s.cfg.Store.GetDelivery(r.Context(), h.ID, did)
	if err != nil {
		return nil, 0, err
	}
	return deliveryProto(d), http.StatusAccepted, nil
}

// ---- events ----

// hooksFor is for how long the webhooks are not read again: a webhook made on
// another replica gets what happens that much later. Requests of those who have
// none then cost the store nothing.
const hooksFor = 2 * time.Second

// hookCache has the webhooks of every owner.
type hookCache struct {
	mu   sync.Mutex
	list []store.Webhook
	at   time.Time // zero = read them
}

func (c *hookCache) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = time.Time{}
}

// allHooks returns the webhooks as they were at most maxAge ago, or the last
// ones known if the store does not answer.
func (s *Server) allHooks(ctx context.Context, maxAge time.Duration) []store.Webhook {
	c := &s.hooks
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < maxAge {
		return c.list
	}
	now := time.Now()
	list, err := s.cfg.Store.ListWebhooks(ctx, "")
	if err != nil {
		if ctx.Err() == nil {
			s.log.ErrorContext(ctx, "webhooks not read, using the last ones known", "err", err)
		}
		return c.list
	}
	c.list, c.at = list, now
	return list
}

// newDelivery is ev on its way to h.
func newDelivery(h store.Webhook, ev proto.Event, order string) (store.Delivery, error) {
	b, err := json.Marshal(ev)
	now := time.Now().UTC()
	return store.Delivery{ID: newID("dlv_"), WebhookID: h.ID, EventID: ev.ID, EventType: ev.Type, SandboxID: ev.Data.SandboxID,
		OrderKey: order, Payload: string(b), State: store.DeliveryPending, NextAttempt: now, CreatedAt: now}, err
}

// eventTimeout bounds the write of the deliveries of an event, or of several.
const eventTimeout = 5 * time.Second

// emit tells the webhooks of sb's owner about sb. Like a usage event it is
// written even if the client has left, and one that can't be written goes to
// the log.
func (s *Server) emit(ctx context.Context, sb store.Sandbox, ne proto.NodeEvent) error {
	return s.toHooks(ctx, hookEvent(sb, ne), sb.OwnerID, sb.APIKeyID, orderOf(sb))
}

func hookEvent(sb store.Sandbox, ne proto.NodeEvent) proto.Event {
	return proto.Event{ID: ne.ID, Type: ne.Type, Timestamp: ne.At, Data: sandboxData(sb, ne)}
}

func orderOf(sb store.Sandbox) string { return "sandbox/" + sb.ID }

// toHooks sends ev, about something that the key keyID of owner made, after the
// earlier ones with the same order.
func (s *Server) toHooks(ctx context.Context, ev proto.Event, owner, keyID, order string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventTimeout)
	defer cancel()
	ds, err := deliveriesOf(s.allHooks(ctx, hooksFor), ev, owner, keyID, order)
	if err == nil {
		err = s.addDeliveries(ctx, ds)
	}
	return err
}

// deliveriesOf are those that toHooks makes, to the webhooks out of hooks that
// want ev.
func deliveriesOf(hooks []store.Webhook, ev proto.Event, owner, keyID, order string) ([]store.Delivery, error) {
	var ds []store.Delivery
	for _, h := range hooks {
		if h.OwnerID != owner || h.Disabled || h.KeyID != "" && h.KeyID != keyID ||
			h.Events != "" && !slices.Contains(strings.Split(h.Events, ","), ev.Type) {
			continue
		}
		d, err := newDelivery(h, ev, order)
		if err != nil {
			return nil, err
		}
		ds = append(ds, d)
	}
	return ds, nil
}

func (s *Server) addDeliveries(ctx context.Context, ds []store.Delivery) error {
	if len(ds) == 0 {
		return nil
	}
	if err := s.cfg.Store.AddDeliveries(ctx, ds); err != nil {
		s.log.ErrorContext(ctx, "events not recorded for their webhooks", "about", ds[0].OrderKey, "type", ds[0].EventType, "event", ds[0].EventID, "deliveries", len(ds), "err", err)
		return err
	}
	s.kickWebhooks()
	return nil
}

func stateAfter(typ string) string {
	switch typ {
	case proto.EventSandboxCreated, proto.EventSandboxStarted:
		return proto.StateRunning
	case proto.EventSandboxPaused:
		return proto.StatePaused
	case proto.EventSandboxStopped:
		return proto.StateHibernated
	case proto.EventSandboxError:
		return proto.StateError
	case proto.EventSandboxDeleted:
		return proto.StateDestroyed
	case proto.EventSandboxLost:
		return proto.StateLost
	case proto.EventSandboxQueued:
		return store.StateQueued
	}
	return ""
}

// handleNodeEvents is POST /internal/v1/nodes/{id}/events. A node tells only
// about its own sandboxes, and only what a node knows first.
func (s *Server) handleNodeEvents(w http.ResponseWriter, r *http.Request) {
	// The token of a node that is connected here needs no look into the store:
	// this comes after every pause and resume.
	nodeID := r.PathValue("id")
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if nc, ok := s.nodes.get(nodeID); !ok || !sameToken(tok, nc.getToken()) {
		if _, _, _, err := s.nodeAuth(r); err != nil {
			if errors.Is(err, errNodeAuth) {
				err = &apiError{code: http.StatusNotFound, msg: "unknown node, register again"}
			}
			s.writeErr(w, r, err)
			return
		}
	}
	var req proto.NodeEvents
	if err := decodeLenient(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	if len(req.Events) > proto.MaxNodeEvents {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("at most %d events at once", proto.MaxNodeEvents)})
		return
	}
	heard := s.eventsOn(r.Context()) || len(s.allHooks(r.Context(), hooksFor)) > 0
	// The node sends the same again when it gave up waiting: go on from there.
	done := 0
	if last, ok := s.toldUpTo.Load(nodeID); ok {
		done = 1 + slices.IndexFunc(req.Events, func(ev proto.NodeEvent) bool { return ev.ID == last })
	}
	for done < len(req.Events) {
		evs := req.Events[done:]
		// What comes before the next sandbox.exited goes together.
		n := slices.IndexFunc(evs, func(ev proto.NodeEvent) bool { return ev.Type == proto.EventSandboxExited })
		if n < 0 {
			n = len(evs)
		}
		err := s.usedConstantly(r.Context(), nodeID, evs[:n])
		if err != nil {
			// all of them again
		} else if n == 0 { // that one also decides when the sandbox is deleted
			n, err = 1, s.nodeExited(r.Context(), nodeID, evs[0])
		} else {
			if heard {
				err = s.nodeTold(r.Context(), nodeID, evs[:n])
			}
			if slept := sleptIn(evs[:n]); err == nil && len(slept) > 0 {
				err = s.cfg.Store.NoteStates(r.Context(), nodeID, slept)
			}
		}
		if err != nil {
			if done > 0 {
				s.toldUpTo.Store(nodeID, req.Events[done-1].ID)
			}
			s.writeErr(w, r, s.storeErr(err)) // the node sends them again; what is recorded stays so once
			return
		}
		done += n
	}
	s.toldUpTo.Delete(nodeID)
	w.WriteHeader(http.StatusNoContent)
}

// sleptIn are the sandboxes that sleep after evs: their room on the node is free.
// That one woke is noted with the next heartbeat, which spares each resume a look
// into the store. Until then its node may be asked for room that it hasn't.
func sleptIn(evs []proto.NodeEvent) map[string]string {
	states := map[string]string{}
	for _, ev := range evs {
		if ev, ok := checked(ev); ok && ev.Type == proto.EventSandboxStopped {
			states[ev.SandboxID] = proto.StateHibernated
		} else {
			delete(states, ev.SandboxID)
		}
	}
	return states
}

// checked is ev with what the gateway makes sure of, and false if a node can't
// have told it.
func checked(ev proto.NodeEvent) (proto.NodeEvent, bool) {
	if !validEventID(ev.ID) || !storableText(ev.SandboxID) {
		return ev, false
	}
	if !validActor(ev.Actor) {
		ev.Actor = ""
	}
	ev.Reason, ev.At = cleanReason(ev.Reason), ev.At.UTC()
	if off := time.Since(ev.At); off < 0 || off > 24*time.Hour { // the node's clock is wrong
		ev.At = time.Now().UTC()
	}
	return ev, true
}

// nodeExited records a sandbox.exited.
func (s *Server) nodeExited(ctx context.Context, nodeID string, told proto.NodeEvent) error {
	ev, ok := checked(told)
	if !ok || ev.Run == nil {
		return nil
	}
	defer s.eventLocks.lock(ev.SandboxID)() // nothing comes after its end, see ended
	sb, err := s.cfg.Store.GetSandbox(ctx, ev.SandboxID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if sb.NodeID == nodeID && sb.State == proto.StateCreating && time.Since(told.At) < runLateFor {
		return &apiError{code: http.StatusServiceUnavailable, msg: "sandbox " + sb.ID + " is still being created"}
	}
	if !maySpeakOf(nodeID, sb) {
		return nil
	}
	return s.runEnded(ctx, sb, *ev.Run, ev)
}

// maySpeakOf reports whether the node nodeID may tell of sb: it has it, the
// create is done, and the gateway hasn't said that it is lost.
func maySpeakOf(nodeID string, sb store.Sandbox) bool {
	return sb.NodeID == nodeID && sb.State != proto.StateCreating && sb.State != proto.StateLost
}

// nodeTold records events of a node, none of them sandbox.exited, in their
// order. If that fails, those before the one it fails for are recorded: the
// node sends all of them again, and gets further each time.
func (s *Server) nodeTold(ctx context.Context, nodeID string, evs []proto.NodeEvent) error {
	err := s.nodeToldAtOnce(ctx, nodeID, evs)
	if err == nil || len(evs) == 1 || ctx.Err() != nil {
		return err
	}
	if err := s.nodeTold(ctx, nodeID, evs[:len(evs)/2]); err != nil {
		return err
	}
	return s.nodeTold(ctx, nodeID, evs[len(evs)/2:])
}

// deliveriesAtOnce is how many deliveries one write has at most: with SQLite
// everybody else waits for it.
const deliveriesAtOnce = 500

func (s *Server) nodeToldAtOnce(ctx context.Context, nodeID string, told []proto.NodeEvent) error {
	var evs []proto.NodeEvent
	var ids []string
	for _, ev := range told {
		switch ev.Type {
		case proto.EventSandboxStarted, proto.EventSandboxPaused, proto.EventSandboxStopped, proto.EventSandboxError,
			proto.EventSandboxCPULimited, proto.EventSandboxCPURestored, proto.EventSandboxResized:
			if ev, ok := checked(ev); ok {
				ev.Run, ev.CPULimit, ev.Size = nil, toldCPULimit(ev), toldSize(ev)
				if ev.Type == proto.EventSandboxResized && ev.Size == nil {
					continue
				}
				evs, ids = append(evs, ev), append(ids, ev.SandboxID)
			}
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	// Nothing comes after the end of a sandbox, see ended. Who holds several of
	// these locks took them in this order, so nobody waits in a circle.
	for _, id := range ids {
		defer s.eventLocks.lock(id)()
	}
	list, err := s.sandboxesOf(ctx, ids)
	if err != nil {
		return err
	}
	byID := map[string]store.Sandbox{}
	for _, sb := range list {
		if maySpeakOf(nodeID, sb) {
			byID[sb.ID] = sb
		}
	}
	evs = slices.DeleteFunc(evs, func(ev proto.NodeEvent) bool { _, ok := byID[ev.SandboxID]; return !ok })
	if len(evs) == 0 {
		return nil
	}
	for _, ev := range evs { // a node tells of each resize, so the last one holds
		if sb := byID[ev.SandboxID]; ev.Size != nil {
			s.noteSize(ctx, &sb, ev.Size)
			byID[sb.ID] = sb
		}
	}
	if s.eventsOn(ctx) {
		var stream []store.Event
		for _, ev := range evs {
			stream = append(stream, aboutSandbox(byID[ev.SandboxID], ev))
		}
		if err := s.cfg.Store.AddNodeEvents(ctx, nodeID, stream); err != nil {
			return err
		}
	}
	hooks := s.allHooks(ctx, hooksFor)
	var ds []store.Delivery
	for _, ev := range evs {
		sb := byID[ev.SandboxID]
		more, err := deliveriesOf(hooks, hookEvent(sb, ev), sb.OwnerID, sb.APIKeyID, orderOf(sb))
		if err != nil {
			return err
		}
		ds = append(ds, more...)
	}
	for len(ds) > 0 {
		n := min(len(ds), deliveriesAtOnce)
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventTimeout) // as in toHooks
		err := s.addDeliveries(wctx, ds[:n])
		cancel()
		if err != nil {
			return err
		}
		if ds = ds[n:]; len(ds) > 0 && ctx.Err() != nil {
			return ctx.Err() // the node has left, and sends them again
		}
	}
	return nil
}

// sandboxesOf reads the sandboxes ids, without those that are gone.
func (s *Server) sandboxesOf(ctx context.Context, ids []string) ([]store.Sandbox, error) {
	if len(ids) != 1 {
		return s.cfg.Store.GetSandboxes(ctx, ids)
	}
	sb, err := s.cfg.Store.GetSandbox(ctx, ids[0])
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return []store.Sandbox{sb}, err
}

// ended emits the last event of a sandbox, once its record is gone or lost.
func (s *Server) ended(ctx context.Context, sb store.Sandbox, ne proto.NodeEvent) {
	defer s.eventLocks.lock(sb.ID)()
	s.emit(ctx, sb, ne)
}

func sameToken(a, b string) bool {
	return b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// validEventID: it goes out as a header.
func validEventID(id string) bool {
	return len(id) > 4 && len(id) <= 64 && strings.HasPrefix(id, "evt_") && !strings.ContainsFunc(id, func(c rune) bool {
		return (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_'
	})
}

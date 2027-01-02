package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/version"
)

// What is on its way to webhooks waits in the store, so it outlives a gateway,
// and any replica can send it. Those about one sandbox go to a webhook one after
// the other: the next one waits until the first arrived or was given up.

const (
	webhookTimeout = 10 * time.Second
	// webhookClaim is after how long another process takes over an attempt.
	webhookClaim = webhookTimeout + 20*time.Second
	// webhookGiveUp ends the attempts for what is older than this at the next
	// failure: behind a webhook that is away for days nothing piles up.
	webhookGiveUp = 24 * time.Hour
	// webhookKept is how long deliveries can be listed and retried.
	webhookKept = 7 * 24 * time.Hour

	webhookPoll = time.Second
	// An endpoint that hangs holds each of its attempts for webhookTimeout.
	// webhookParallel bounds the sockets and goroutines of that, and hookSlots
	// how much of it one owner gets.
	webhookParallel = 256
	webhookPerOwner = 32
	webhookPerHook  = 4
	// webhookAtStore is how many attempts use the store at the same time. More
	// would only queue for its connections, in front of requests.
	webhookAtStore   = 8
	webhookDueAtOnce = 500 // more than webhookParallel: a full page always has one to begin
)

// webhookPauses are those between attempts. After the last one it is given up.
var webhookPauses = []time.Duration{
	5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour,
}

var errNotPublic = errors.New("the address is not public")

// newWebhookClient sends to public addresses only. The check is on the address
// that is dialed, whatever the name resolved to a moment before.
func newWebhookClient(anywhere bool) *http.Client {
	d := &net.Dialer{Timeout: webhookTimeout}
	if !anywhere {
		d.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || egress.IsPrivate(ap.Addr()) {
				return errNotPublic
			}
			return nil
		}
	}
	return &http.Client{
		Timeout: webhookTimeout,
		Transport: &http.Transport{ // no Proxy: it would dial in our place
			DialContext:            d.DialContext,
			TLSHandshakeTimeout:    webhookTimeout,
			MaxIdleConnsPerHost:    webhookPerHook,
			IdleConnTimeout:        30 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			ForceAttemptHTTP2:      true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// signWebhook is the signature of Standard Webhooks for one secret.
func signWebhook(secret, id, timestamp, body string) (string, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, webhookSecretPrefix))
	if err != nil || len(key) == 0 {
		return "", errors.New("the stored secret is not one")
	}
	mac := hmac.New(sha256.New, key)
	io.WriteString(mac, id+"."+timestamp+"."+body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// webhookSignatures signs with the secret of h, and with the one before it
// while that is still good.
func (s *Server) webhookSignatures(h store.Webhook, id string, now time.Time, body string) (string, error) {
	sealed := []string{h.Secret}
	if h.PrevSecret != "" && h.PrevUntil != nil && now.Before(*h.PrevUntil) {
		sealed = append(sealed, h.PrevSecret)
	}
	var out []string
	for _, v := range sealed {
		secret, err := cluster.Decrypt(s.webhookKey, v)
		if err != nil {
			return "", errors.New("the secret can't be decrypted: rotate it")
		}
		sig, err := signWebhook(secret, id, strconv.FormatInt(now.Unix(), 10), body)
		if err != nil {
			return "", err
		}
		out = append(out, sig)
	}
	return strings.Join(out, " "), nil
}

// kickWebhooks has webhookLoop look for something to send now.
func (s *Server) kickWebhooks() {
	select {
	case s.hookKick <- struct{}{}:
	default:
	}
}

// hookSlots has the attempts that run in this gateway.
type hookSlots struct {
	mu            sync.Mutex
	running       map[string]bool // by delivery
	owners, hooks map[string]int
}

func newHookSlots() *hookSlots {
	return &hookSlots{running: map[string]bool{}, owners: map[string]int{}, hooks: map[string]int{}}
}

// perOwner is how many attempts one owner may have now. It shrinks as the slots
// fill, so that some stay free for an owner who has none: 8 owners whose
// endpoints all hang get 22 at most and leave 87, 64 get 4 and leave 15.
func (h *hookSlots) perOwner() int {
	return max(1, min(webhookPerOwner, (webhookParallel-len(h.running))/4))
}

// take reports whether d may begin, and counts it until give.
func (h *hookSlots) take(d store.Delivery) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.running) >= webhookParallel || h.running[d.ID] || h.hooks[d.WebhookID] >= webhookPerHook || h.owners[d.OwnerID] >= h.perOwner() {
		return false
	}
	h.running[d.ID] = true
	h.hooks[d.WebhookID]++
	h.owners[d.OwnerID]++
	return true
}

func (h *hookSlots) give(d store.Delivery) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.running, d.ID)
	if h.hooks[d.WebhookID]--; h.hooks[d.WebhookID] == 0 {
		delete(h.hooks, d.WebhookID)
	}
	if h.owners[d.OwnerID]--; h.owners[d.OwnerID] == 0 {
		delete(h.owners, d.OwnerID)
	}
}

// full returns those that may begin nothing now: fewer than webhookParallel
// owners, and at most webhookParallel/webhookPerHook webhooks. ok is false if
// nobody may.
func (h *hookSlots) full() (skip store.DueSkip, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.running) >= webhookParallel {
		return skip, false
	}
	for id, n := range h.owners {
		if n >= h.perOwner() {
			skip.Owners = append(skip.Owners, id)
		}
	}
	for id, n := range h.hooks {
		if n >= webhookPerHook {
			skip.Webhooks = append(skip.Webhooks, id)
		}
	}
	return skip, true
}

func (s *Server) webhookLoop() {
	t := time.NewTicker(webhookPoll)
	defer t.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := newHookSlots()
	for {
		maxAge := time.Duration(0)
		select {
		case <-s.baseCtx.Done():
			return
		case <-s.handover.leaving:
			return // the other replicas go on
		case <-s.movedOn:
			return
		case <-s.hookKick:
			maxAge = hooksFor
		case <-t.C:
			maxAge = 10 * time.Second // where nobody has one, hardly a query
		}
		if len(s.allHooks(s.baseCtx, maxAge)) == 0 {
			continue
		}
		skip, ok := slots.full()
		if !ok {
			continue // whoever ends first looks again
		}
		due, err := s.cfg.Store.DueDeliveries(s.baseCtx, time.Now().UTC(), webhookDueAtOnce, skip)
		if err != nil {
			if s.baseCtx.Err() == nil {
				s.log.Warn("webhooks: could not read what is due, will retry", "err", err)
			}
			continue
		}
		began := false
		for _, d := range due {
			if !slots.take(d) {
				continue // whoever ends first looks again
			}
			began = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.attempt(d)
				slots.give(d)
				s.kickWebhooks()
			}()
		}
		if began && len(due) == webhookDueAtOnce {
			s.kickWebhooks() // others may be due behind this page: some of it is full now
		}
	}
}

// attempt sends d once, unless another replica does, and records how it went.
func (s *Server) attempt(d store.Delivery) {
	ctx := s.baseCtx
	s.hookStore <- struct{}{}
	defer func() { <-s.hookStore }()
	ok, err := s.cfg.Store.ClaimDelivery(ctx, d, time.Now().UTC().Add(webhookClaim))
	if err != nil || !ok {
		if err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "webhooks: could not begin a delivery, will retry", "delivery", d.ID, "err", err)
		}
		return
	}
	d.Attempts++
	h, err := s.cfg.Store.GetWebhook(ctx, d.WebhookID)
	if errors.Is(err, store.ErrNotFound) {
		return // its deliveries went with it
	}
	status := 0
	if err == nil {
		<-s.hookStore // the endpoint may take its time
		status, err = s.send(ctx, h, d)
		s.hookStore <- struct{}{}
	}
	if ctx.Err() != nil {
		return // this gateway stops: the claim runs out and somebody sends it again
	}
	now := time.Now().UTC()
	d.Status, d.Error = status, ""
	switch {
	case err == nil:
		d.State, d.DoneAt = store.DeliveryDelivered, &now
	case d.Attempts > len(webhookPauses) || now.Sub(d.CreatedAt) > webhookGiveUp:
		d.State, d.DoneAt, d.Error = store.DeliveryFailed, &now, deliveryError(err)
		s.log.WarnContext(ctx, "webhook delivery given up", "webhook", d.WebhookID, "delivery", d.ID, "attempts", d.Attempts, "err", d.Error)
	default:
		pause := webhookPauses[d.Attempts-1]
		d.NextAttempt, d.Error = now.Add(pause+rand.N(pause/5)), deliveryError(err)
	}
	if err := s.cfg.Store.FinishDelivery(ctx, d); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "webhooks: the end of a delivery is not recorded, it goes out again", "delivery", d.ID, "err", err)
	}
}

// deliveryError is err without the URL, which its owner knows and which may
// hold a token of theirs.
func deliveryError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return fmt.Sprintf("no answer within %s", webhookTimeout)
		}
		err = ue.Err
	}
	if errors.Is(err, errNotPublic) {
		return errNotPublic.Error() // not which one: the name may be of our network
	}
	return cleanReason(err.Error())
}

// send makes the request of one attempt. Any 2xx is a success. The answer's
// body is nobody's business: it is neither kept nor shown.
func (s *Server) send(ctx context.Context, h store.Webhook, d store.Delivery) (int, error) {
	// The rules may have changed since it was stored.
	if err := s.checkWebhook(h, nil); err != nil {
		return 0, err
	}
	now := time.Now()
	sig, err := s.webhookSignatures(h, d.EventID, now, d.Payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, strings.NewReader(d.Payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Safepit/"+version.Version)
	req.Header.Set("webhook-id", d.EventID)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
	req.Header.Set("webhook-signature", sig)
	resp, err := s.hookClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // so that the connection can be used again
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("http %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

// pruneSent forgets deliveries past webhookKept, answers past callKept and what
// keys were used for past activityKept.
func (s *Server) pruneSent(ctx context.Context, now time.Time) {
	if now.Sub(s.hooksPrunedAt) < pruneHistoryEvery {
		return
	}
	s.hooksPrunedAt = now
	if _, err := s.cfg.Store.PruneDeliveries(ctx, now.Add(-webhookKept)); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "old webhook deliveries are still in the store, will retry", "err", err)
	}
	if _, err := s.cfg.Store.PruneCalls(ctx, now); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "old Idempotency-Keys are still in the store, will retry", "err", err)
	}
	if err := s.cfg.Store.PruneKeyActivity(ctx, now.Add(-activityKept)); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "what API keys were used for long ago is still in the store, will retry", "err", err)
	}
}

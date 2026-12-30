package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// endpoints stands in for the network: those of hang.test never answer and
// never time out, those of refuse.test refuse, and the rest take what they get.
// So what a test waits for either comes or never does, however slow the machine.
type endpoints struct {
	mu      sync.Mutex
	running map[string]int // requests that hang, by path
	hanging int
	most    int // that hung at the same time
	tried   int
	got     []string // webhook-ids, as they were taken
}

func (e *endpoints) RoundTrip(r *http.Request) (*http.Response, error) {
	io.Copy(io.Discard, r.Body)
	r.Body.Close()
	e.mu.Lock()
	e.tried++
	switch r.URL.Host {
	case "hang.test":
		e.running[r.URL.Path]++
		e.hanging++
		e.most = max(e.most, e.hanging)
		e.mu.Unlock()
		<-r.Context().Done()
		e.mu.Lock()
		e.running[r.URL.Path]--
		e.hanging--
		e.mu.Unlock()
		return nil, r.Context().Err()
	case "refuse.test":
		e.mu.Unlock()
		return nil, errors.New("connection refused")
	}
	e.got = append(e.got, r.Header.Get("webhook-id"))
	e.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
}

func (e *endpoints) see(f func() bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return f()
}

func (e *endpoints) took(event string) func() bool {
	return func() bool {
		return e.see(func() bool {
			for _, id := range e.got {
				if id == event {
					return true
				}
			}
			return false
		})
	}
}

func fairnessServer(t *testing.T, st store.Store) (*testServer, *endpoints) {
	s := newTestServer(t, st, func(c *Config) { c.WebhooksAnywhere, c.PolicyKey = true, "p" })
	e := &endpoints{running: map[string]int{}}
	s.hookClient.Transport, s.hookClient.Timeout = e, 0
	return s, e
}

// ownerHook is addHook for an owner without a key.
func (s *testServer) ownerHook(owner, url string) string {
	s.t.Helper()
	h, err := s.cfg.Store.GetWebhook(s.t.Context(), s.addHook("a", url).ID)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.cfg.Store.DeleteWebhook(s.t.Context(), h.ID); err != nil {
		s.t.Fatal(err)
	}
	h.OwnerID = owner
	if err := s.cfg.Store.CreateWebhook(s.t.Context(), h, maxWebhooks); err != nil {
		s.t.Fatal(err)
	}
	s.hooks.forget()
	return h.ID
}

// tell adds one event of each of that many sandboxes for a webhook.
func (s *testServer) tell(hook, event string, sandboxes int) {
	s.t.Helper()
	at := time.Now().UTC()
	var ds []store.Delivery
	for i := range sandboxes {
		id := fmt.Sprintf("%s-%d", event, i)
		ds = append(ds, store.Delivery{ID: hook + id, WebhookID: hook, EventID: id, EventType: "x", OrderKey: fmt.Sprintf("sandbox/%d", i), Payload: "{}", NextAttempt: at, CreatedAt: at})
	}
	if err := s.cfg.Store.AddDeliveries(s.t.Context(), ds); err != nil {
		s.t.Fatal(err)
	}
	s.kickWebhooks()
}

// Endpoints that hang keep nobody else waiting: not with more due than one look
// reads, not with many webhooks, and not with many owners.
func TestWebhookOfOthersWhileEndpointsHang(t *testing.T) {
	for _, c := range []struct {
		name                     string
		owners, hooks, sandboxes int
	}{
		{"more sandboxes than one look reads", 1, 1, webhookDueAtOnce + 5},
		{"8 webhooks of one owner", 1, 8, 5},
		{"20 webhooks of one owner", 1, 20, 5},
		{"40 owners", 40, 1, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, e := fairnessServer(t, store.NewMemory())
			good := s.addHook("b", "http://good.test").ID
			for o := range c.owners {
				for h := range c.hooks {
					s.tell(s.ownerHook(fmt.Sprintf("bad%d", o), fmt.Sprintf("http://hang.test/%d/%d", o, h)), "bad", c.sandboxes)
				}
			}
			// 32 is all that an earlier gateway would do at once.
			until(t, "the endpoints hang", func() bool {
				return e.see(func() bool { return e.hanging >= min(32, webhookPerHook*c.owners*c.hooks) })
			})
			s.tell(good, "good", 1)
			until(t, "the event of the other owner", e.took("good-0"))
			e.see(func() bool {
				for path, n := range e.running {
					if n > webhookPerHook {
						t.Errorf("%d requests at once to %s", n, path)
					}
				}
				if e.most > webhookParallel {
					t.Errorf("%d requests at once", e.most)
				}
				return true
			})
		})
	}
}

// Neither does an owner lose their other webhooks to a few that hang.
func TestWebhookOfAnOwnerWhoseOthersHang(t *testing.T) {
	s, e := fairnessServer(t, store.NewMemory())
	good := s.ownerHook("bad", "http://good.test")
	for h := range 7 {
		s.tell(s.ownerHook("bad", fmt.Sprintf("http://hang.test/%d", h)), "bad", 100)
	}
	until(t, "the endpoints hang", func() bool { return e.see(func() bool { return e.hanging == 7*webhookPerHook }) })
	s.tell(good, "good", 1)
	until(t, "the event for the good one", e.took("good-0"))
}

// What owners get whose endpoints all hang, with as much due as you like.
func TestHookSlots(t *testing.T) {
	for _, c := range []struct{ owners, each, free int }{
		{1, 32, 224}, {4, 32, 128}, {8, 22, 87}, {32, 8, 31}, {64, 4, 15}, {255, 1, 1},
	} {
		h := newHookSlots()
		n := 0
		for more := true; more; {
			more = false
			for o := range c.owners { // each in turn
				d := store.Delivery{ID: fmt.Sprint(n), OwnerID: fmt.Sprint(o), WebhookID: fmt.Sprintf("%d/%d", o, n%maxWebhooks)}
				if h.take(d) {
					n, more = n+1, true
				}
				if h.take(d) {
					t.Fatal("a delivery that runs began again")
				}
			}
		}
		most := 0
		for _, n := range h.owners {
			most = max(most, n)
		}
		if free := webhookParallel - len(h.running); most != c.each || free != c.free {
			t.Errorf("%d owners: at most %d each and %d free, want %d and %d", c.owners, most, free, c.each, c.free)
		}
		skip, ok := h.full()
		if !ok || len(skip.Owners) != c.owners || len(skip.Webhooks) > webhookParallel/webhookPerHook {
			t.Errorf("%d owners: %d of them and %d webhooks are full, %v", c.owners, len(skip.Owners), len(skip.Webhooks), ok)
		}
		if !h.take(store.Delivery{ID: "new", OwnerID: "new", WebhookID: "new"}) {
			t.Errorf("%d owners: no slot for another one", c.owners)
		}
	}
	h := newHookSlots()
	for i := range webhookParallel {
		d := store.Delivery{ID: fmt.Sprint(i), OwnerID: fmt.Sprint(i), WebhookID: fmt.Sprint(i)}
		if !h.take(d) {
			t.Fatalf("owner %d has no slot", i)
		}
		defer func() {
			if h.give(d); i == 0 && len(h.running)+len(h.owners)+len(h.hooks) != 0 {
				t.Errorf("left after the end: %+v", h)
			}
		}()
	}
	if _, ok := h.full(); ok || h.take(store.Delivery{ID: "x", OwnerID: "x", WebhookID: "x"}) {
		t.Error("more attempts than slots")
	}
}

// The attempts don't come to the store all at once.
func TestWebhookAttemptsAtTheStore(t *testing.T) {
	st := newBadStore()
	s, e := fairnessServer(t, st)
	var mu sync.Mutex
	now, most := 0, 0
	st.on("ClaimDelivery", func(int) error {
		mu.Lock()
		now++
		most = max(most, now)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		now--
		mu.Unlock()
		return nil
	})
	const owners = 60
	for o := range owners {
		s.tell(s.ownerHook(fmt.Sprint(o), "http://good.test"), fmt.Sprintf("e%d", o), 2)
	}
	until(t, "every event", func() bool { return e.see(func() bool { return len(e.got) == 2*owners }) })
	mu.Lock()
	defer mu.Unlock()
	if most > webhookAtStore {
		t.Errorf("%d attempts at the store at once, want at most %d", most, webhookAtStore)
	}
}

// A page that is full is no reason to ask again and again: each look but those
// of the clock follows an event that was recorded or an attempt.
func TestWebhookLooksWhileAnEndpointHangs(t *testing.T) {
	st := newBadStore()
	s, e := fairnessServer(t, st)
	bad := s.addHook("a", "http://hang.test").ID
	start := time.Now()
	s.tell(bad, "bad", 2000)
	until(t, "the endpoint hangs", func() bool { return e.see(func() bool { return e.hanging == webhookPerHook }) })
	time.Sleep(200 * time.Millisecond) // time enough for thousands
	looks, ticks := st.called("DueDeliveries"), int(time.Since(start)/webhookPoll)+1
	if most := 1 + webhookPerHook + ticks; looks > most {
		t.Errorf("%d looks at what is due, want at most %d", looks, most)
	}
}

// A gateway stops at once, with every request it may have under way.
func TestWebhookCloseWhileEndpointsHang(t *testing.T) {
	s, e := fairnessServer(t, store.NewMemory())
	for h := range 20 {
		s.tell(s.ownerHook("bad", fmt.Sprintf("http://hang.test/%d", h)), "bad", 5)
	}
	until(t, "the endpoints hang", func() bool { return e.see(func() bool { return e.hanging >= 32 }) })
	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("it waits for the endpoints")
	}
	if e.see(func() bool { return e.hanging > 0 }) {
		t.Error("requests go on after Close")
	}
}

// Two gateways on one store: each event arrives once and those of a sandbox in
// order, while other endpoints hang and refuse.
func TestWebhookTwoGateways(t *testing.T) {
	st := store.NewMemory()
	s, e := fairnessServer(t, st)
	other := newTestServer(t, st, func(c *Config) { c.WebhooksAnywhere, c.PolicyKey = true, "p" })
	other.hookClient.Transport, other.hookClient.Timeout = e, 0
	good := s.addHook("b", "http://good.test").ID
	s.tell(s.addHook("a", "http://hang.test").ID, "hang", 50)
	s.tell(s.addHook("a", "http://refuse.test").ID, "refuse", 50)
	const boxes, each = 20, 5
	for i := range each {
		s.tell(good, fmt.Sprint(i), boxes)
		other.kickWebhooks()
	}
	until(t, "every event", func() bool { return e.see(func() bool { return len(e.got) >= boxes*each }) })
	last := map[string]string{}
	for _, id := range e.got {
		event, box, _ := strings.Cut(id, "-")
		if event <= last[box] {
			t.Errorf("sandbox %s: event %s after %s", box, event, last[box])
		}
		last[box] = event
	}
}

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// toldServer has the node n1, somebody who follows the events of all owners, and
// a webhook wh_a and wh_b of each owner that takes everything, with wh_paused
// for one type.
func toldServer(t *testing.T, st store.Store) *testServer {
	t.Helper()
	s := newTestServer(t, st, nil)
	s.addNode(http.NotFoundHandler())
	now := time.Now().UTC()
	if err := st.CreateAdminToken(t.Context(), store.AdminToken{ID: "adm_1", Hash: "h", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, h := range []store.Webhook{{ID: "wh_a", OwnerID: "a"}, {ID: "wh_b", OwnerID: "b"}, {ID: "wh_paused", OwnerID: "a", Events: proto.EventSandboxPaused}} {
		h.URL, h.CreatedAt, h.UpdatedAt = "https://hooks.invalid/", now, now
		if err := st.CreateWebhook(t.Context(), h, 9); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func (s *testServer) nodeTells(want int, evs ...proto.NodeEvent) {
	s.t.Helper()
	b, err := json.Marshal(proto.NodeEvents{Events: evs})
	if err != nil {
		s.t.Fatal(err)
	}
	if rec := s.nodeCall("POST", "n1/events", "node-token-1", string(b), ""); rec.Code != want {
		s.t.Errorf("events: %d %s, want %d", rec.Code, rec.Body, want)
	}
}

// told is all that is recorded, in its order: the stream, then what goes to each
// webhook.
func (s *testServer) told() []string {
	s.t.Helper()
	page, err := s.cfg.Store.ListEvents(s.t.Context(), store.EventQuery{After: -1, Limit: 100_000})
	if err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, ev := range page.Events {
		out = append(out, fmt.Sprintf("stream %s %s %s %s %s %v %s", ev.ID, ev.Type, ev.OwnerID, ev.SandboxID, ev.State, ev.At, ev.Data))
	}
	for _, id := range []string{"wh_a", "wh_b", "wh_paused"} {
		ds, err := s.cfg.Store.ListDeliveries(s.t.Context(), id, 0, 100_000)
		if err != nil {
			s.t.Fatal(err)
		}
		slices.Reverse(ds)
		for _, d := range ds {
			out = append(out, fmt.Sprintf("%s %s %s %s %s %s", id, d.EventID, d.EventType, d.SandboxID, d.OrderKey, d.Payload))
		}
	}
	return out
}

func memoryAndSQLite(t *testing.T, test func(t *testing.T, open func() store.Store)) {
	t.Run("memory", func(t *testing.T) { test(t, func() store.Store { return store.NewMemory() }) })
	t.Run("sqlite", func(t *testing.T) {
		test(t, func() store.Store {
			st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			return st
		})
	})
}

// A request with many events leaves behind what the same events do one by one.
func TestNodeEventsTogether(t *testing.T) {
	memoryAndSQLite(t, func(t *testing.T, open func() store.Store) {
		for seed := range uint64(6) {
			rnd, at := rand.New(rand.NewPCG(seed, 1)), time.Now().Add(-time.Minute).UTC().Truncate(time.Millisecond)
			var requests [][]proto.NodeEvent
			var all []proto.NodeEvent
			kinds := []string{proto.EventSandboxStarted, proto.EventSandboxPaused, proto.EventSandboxStopped, proto.EventSandboxError, proto.EventSandboxExited,
				proto.EventSandboxDeleted, "sandbox.born"}
			for range 5 {
				var evs []proto.NodeEvent
				for range 1 + rnd.IntN(40) {
					code := rnd.IntN(3)
					ev := proto.NodeEvent{ID: fmt.Sprintf("evt_%d", len(all)), SandboxID: fmt.Sprintf("sb%d", rnd.IntN(9)), Type: kinds[rnd.IntN(len(kinds))], At: at, Actor: "someone",
						Reason: "why\x00 \xff not", Run: &proto.SandboxRun{State: proto.RunExited, ExitedAt: &at, ExitCode: &code}}
					switch rnd.IntN(12) {
					case 0:
						ev.ID += "\r\nx: y"
					case 1:
						ev.SandboxID += "\x00"
					case 2:
						ev.Actor = "x\ny"
					case 3:
						ev.Run = nil
					case 4, 5:
						if len(all) > 0 {
							ev = all[rnd.IntN(len(all))] // again
						}
					}
					evs, all = append(evs, ev), append(all, ev)
				}
				requests = append(requests, evs)
			}
			after := func(send func(s *testServer, evs []proto.NodeEvent)) []string {
				st := open()
				s := toldServer(t, st)
				for i := range 8 {
					sb := store.Sandbox{ID: fmt.Sprintf("sb%d", i), OwnerID: string("ab"[i%2]), TemplateID: "base", NodeID: "n1", Runtime: "local", State: proto.StateRunning,
						Metadata: map[string]string{"n": fmt.Sprint(i)}, CreatedAt: at}
					switch i {
					case 5:
						sb.State = proto.StateLost
					case 6:
						sb.State = proto.StateError
					case 7:
						sb.NodeID = "n2"
					}
					if err := st.CreateSandbox(t.Context(), sb); err != nil {
						t.Fatal(err)
					}
					if err := st.SetSandboxRun(t.Context(), sb.ID, store.RunChange{To: encodeRun(proto.SandboxRun{State: proto.RunRunning, PID: 7, StartedAt: at.Add(-time.Hour)})}); err != nil {
						t.Fatal(err)
					}
				}
				for _, evs := range requests {
					send(s, evs)
				}
				return s.told()
			}
			together := after(func(s *testServer, evs []proto.NodeEvent) { s.nodeTells(http.StatusNoContent, evs...) })
			apart := after(func(s *testServer, evs []proto.NodeEvent) {
				for _, ev := range evs {
					s.nodeTells(http.StatusNoContent, ev)
				}
			})
			if len(apart) < 40 || !slices.Equal(together, apart) {
				t.Fatalf("seed %d: together\n%s\none by one\n%s", seed, strings.Join(together, "\n"), strings.Join(apart, "\n"))
			}
		}
	})
}

// pickyEvents doesn't take the event bad.
type pickyEvents struct {
	*store.Memory
	bad, hookBad         string
	reads, stream, hooks int // how often it was asked
}

func (p *pickyEvents) GetSandbox(ctx context.Context, id string) (store.Sandbox, error) {
	p.reads++
	return p.Memory.GetSandbox(ctx, id)
}

func (p *pickyEvents) AddNodeEvents(ctx context.Context, nodeID string, evs []store.Event) error {
	p.stream++
	if slices.ContainsFunc(evs, func(ev store.Event) bool { return ev.ID == p.bad }) {
		return errChaos
	}
	return p.Memory.AddNodeEvents(ctx, nodeID, evs)
}

func (p *pickyEvents) AddDeliveries(ctx context.Context, ds []store.Delivery) error {
	p.hooks++
	if slices.ContainsFunc(ds, func(d store.Delivery) bool { return d.EventID == p.hookBad }) {
		return errChaos
	}
	return p.Memory.AddDeliveries(ctx, ds)
}

// The database may be far away: it isn't asked for each event.
func TestNodeEventsAreFewWrites(t *testing.T) {
	st := &pickyEvents{Memory: store.NewMemory()}
	s := toldServer(t, st)
	var evs []proto.NodeEvent
	for i := range proto.MaxNodeEvents {
		s.addSandbox(fmt.Sprintf("sb%d", i), "a")
		evs = append(evs, proto.NodeEvent{ID: fmt.Sprintf("evt_%d", i), SandboxID: fmt.Sprintf("sb%d", i), Type: proto.EventSandboxPaused, At: time.Now()})
	}
	s.nodeTells(http.StatusNoContent, evs...)
	if n := len(s.told()); n != 3*proto.MaxNodeEvents || st.reads != 0 || st.stream != 1 || st.hooks != 1 {
		t.Errorf("%d recorded with %d reads of one sandbox, %d writes to the stream and %d for the webhooks", n, st.reads, st.stream, st.hooks)
	}
}

// An event that can't be recorded holds up those behind it, not those before it.
func TestNodeEventThatFailsAmongOthers(t *testing.T) {
	for _, c := range []pickyEvents{{bad: "evt_6"}, {hookBad: "evt_6"}, {bad: "evt_0"}, {hookBad: "evt_9"}} {
		t.Run(c.bad+c.hookBad, func(t *testing.T) {
			st := &pickyEvents{Memory: store.NewMemory(), bad: c.bad, hookBad: c.hookBad}
			s := toldServer(t, st)
			var evs []proto.NodeEvent
			for i := range 10 {
				s.addSandbox(fmt.Sprintf("sb%d", i), "a")
				evs = append(evs, proto.NodeEvent{ID: fmt.Sprintf("evt_%d", i), SandboxID: fmt.Sprintf("sb%d", i), Type: proto.EventSandboxStopped, At: time.Now()})
			}
			deliveries := func() (ids []string) {
				ds, _ := st.ListDeliveries(t.Context(), "wh_a", 0, 100)
				for _, d := range ds {
					ids = append(ids, d.EventID)
				}
				slices.Reverse(ids)
				return ids
			}
			var want []string
			for _, ev := range evs {
				if ev.ID == c.bad+c.hookBad {
					break
				}
				want = append(want, ev.ID)
			}
			for range 2 {
				s.nodeTells(http.StatusServiceUnavailable, evs...)
				if got := deliveries(); !slices.Equal(got, want) {
					t.Fatalf("recorded %v, want %v", got, want)
				}
			}
			st.bad, st.hookBad = "", ""
			s.nodeTells(http.StatusNoContent, evs...)
			page, err := st.ListEvents(t.Context(), store.EventQuery{After: -1, Limit: 100})
			if err != nil || len(page.Events) != 10 || len(deliveries()) != 10 || !slices.IsSorted(deliveries()) {
				t.Fatalf("%d events, %v; deliveries %v", len(page.Events), err, deliveries())
			}
		})
	}
}

// The ends of commands go one by one, so a request with many may take longer
// than the node waits. When it comes again what is dealt with costs nothing, or
// it might never end.
func TestNodeEventsGoOn(t *testing.T) {
	st := &pickyEvents{Memory: store.NewMemory(), bad: "evt_60"}
	s := toldServer(t, st)
	run := encodeRun(proto.SandboxRun{State: proto.RunRunning, StartedAt: time.Now().Add(-time.Minute)})
	var evs []proto.NodeEvent
	for i := range 100 {
		id := fmt.Sprintf("sb%d", i)
		s.addSandbox(id, "a")
		ev := proto.NodeEvent{ID: fmt.Sprintf("evt_%d", i), SandboxID: id, Type: proto.EventSandboxPaused, At: time.Now()}
		if i%2 == 1 {
			ev.Type, ev.Run = proto.EventSandboxExited, &proto.SandboxRun{State: proto.RunExited}
			if err := st.SetSandboxRun(t.Context(), id, store.RunChange{To: run}); err != nil {
				t.Fatal(err)
			}
		}
		evs = append(evs, ev)
	}
	for range 2 {
		st.reads = 0
		s.nodeTells(http.StatusServiceUnavailable, evs...)
	}
	if st.reads != 1 {
		t.Errorf("60 events that were dealt with cost %d reads", st.reads-1)
	}
	st.bad = ""
	s.nodeTells(http.StatusNoContent, evs[50:]...) // the oldest are gone, there were too many
	s.nodeTells(http.StatusNoContent, evs...)      // finished: nothing is left out unseen
	page, err := st.ListEvents(t.Context(), store.EventQuery{After: -1, Limit: 200})
	if err != nil || len(page.Events) != 100 {
		t.Fatalf("%d events, %v", len(page.Events), err)
	}
	for i, ev := range page.Events {
		if ev.ID != fmt.Sprintf("evt_%d", i) {
			t.Fatalf("event %d is %s", i, ev.ID)
		}
	}
	if _, ok := s.toldUpTo.Load("n1"); ok {
		t.Error("a finished request is still noted")
	}
}

// The end of the command of a sandbox that is still being created comes back
// later; what the node told before it is recorded, and what comes after it waits.
func TestNodeEventsAroundACreate(t *testing.T) {
	st := store.NewMemory()
	s := toldServer(t, st)
	s.addSandbox("sb1", "a")
	if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: "sb2", OwnerID: "a", TemplateID: "base", NodeID: "n1", Runtime: "local", State: proto.StateCreating}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSandboxRun(t.Context(), "sb2", store.RunChange{To: encodeRun(proto.SandboxRun{State: proto.RunRunning, StartedAt: time.Now().Add(-time.Minute)})}); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	evs := []proto.NodeEvent{
		{ID: "evt_1", SandboxID: "sb1", Type: proto.EventSandboxPaused, At: at},
		{ID: "evt_2", SandboxID: "sb2", Type: proto.EventSandboxExited, At: at, Run: &proto.SandboxRun{State: proto.RunExited}},
		{ID: "evt_3", SandboxID: "sb2", Type: proto.EventSandboxPaused, At: at},
		{ID: "evt_4", SandboxID: "sb1", Type: proto.EventSandboxStarted, At: at},
	}
	ids := func() string {
		page, err := st.ListEvents(t.Context(), store.EventQuery{After: -1, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, ev := range page.Events {
			out = append(out, ev.ID)
		}
		return strings.Join(out, " ")
	}
	s.nodeTells(http.StatusServiceUnavailable, evs...)
	if got := ids(); got != "evt_1" {
		t.Fatalf("recorded %q", got)
	}
	sb, _ := st.GetSandbox(t.Context(), "sb2")
	sb.State = proto.StateRunning
	if err := st.UpdateSandbox(t.Context(), sb); err != nil {
		t.Fatal(err)
	}
	s.nodeTells(http.StatusNoContent, evs...)
	if got := ids(); got != "evt_1 evt_2 evt_3 evt_4" {
		t.Fatalf("recorded %q", got)
	}
}

// Requests about the same sandboxes, the ends of their commands and their
// deletes at the same time: nobody waits for ever, each event is there once and
// in the order it was told, and nothing comes after the end.
func TestNodeEventsBesideDeletes(t *testing.T) {
	memoryAndSQLite(t, func(t *testing.T, open func() store.Store) {
		st := open()
		s := toldServer(t, st)
		const boxes, senders, rounds = 16, 4, 12
		for i := range boxes {
			id := fmt.Sprintf("sb%02d", i)
			s.addSandbox(id, string("ab"[i%2]))
			if err := st.SetSandboxRun(t.Context(), id, store.RunChange{To: encodeRun(proto.SandboxRun{State: proto.RunRunning, StartedAt: time.Now()})}); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		for g := range senders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rnd := rand.New(rand.NewPCG(uint64(g), 2))
				for r := range rounds {
					var evs []proto.NodeEvent
					for i, box := range append(rnd.Perm(boxes), rnd.Perm(boxes)...) {
						ev := proto.NodeEvent{ID: fmt.Sprintf("evt_%d_%04d", g, r*100+i), SandboxID: fmt.Sprintf("sb%02d", box), Type: proto.EventSandboxPaused, At: time.Now()}
						if rnd.IntN(30) == 0 {
							ev.Type, ev.Run = proto.EventSandboxExited, &proto.SandboxRun{State: proto.RunExited}
						}
						evs = append(evs, ev)
					}
					s.nodeTells(http.StatusNoContent, evs...)
					s.nodeTells(http.StatusNoContent, evs...) // the answer was lost
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range boxes - 2 { // two stay
				sb, err := st.GetSandbox(t.Context(), fmt.Sprintf("sb%02d", i))
				if err != nil {
					t.Error(err)
					return
				}
				ne := proto.NodeEvent{ID: "evt_end_" + sb.ID, Type: proto.EventSandboxDeleted, At: time.Now()}
				if err := st.DeleteSandbox(t.Context(), sb.ID, aboutSandbox(sb, ne)); err != nil {
					t.Error(err)
				}
				s.ended(t.Context(), sb, ne)
			}
		}()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Fatal("somebody waits for ever")
		}
		last, seen, ends := map[string]string{}, map[string]bool{}, 0
		for _, line := range s.told() {
			f := strings.Fields(line)
			to, id, box := f[0], f[1], f[4]
			if to != "stream" {
				box = f[3]
			}
			if seen[to+id] {
				t.Errorf("%s: %s twice", to, id)
			}
			seen[to+id] = true
			if end := to + "end" + box; last[end] != "" {
				t.Errorf("%s: %s after the end of %s", to, id, box)
			} else if strings.HasPrefix(id, "evt_end_") {
				last[end] = id
				ends++
				continue
			}
			from := to + box + id[:len("evt_0")]
			if id <= last[from] {
				t.Errorf("%s: %s after %s", to, id, last[from])
			}
			last[from] = id
		}
		if want := 2 * (boxes - 2); ends != want {
			t.Errorf("%d ends, want %d", ends, want)
		}
		if len(s.eventLocks.locks) != 0 {
			t.Errorf("%d locks are left", len(s.eventLocks.locks))
		}
	})
}

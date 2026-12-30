package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func badWebhookServer(t *testing.T) (*testServer, *badStore) {
	t.Helper()
	st := newBadStore()
	s := newTestServer(t, st, func(c *Config) { c.WebhooksAnywhere = true })
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	return s, st
}

// An event of a node that isn't recorded is refused, so that the node sends it
// again; then it goes out once.
func TestNodeEventNotRecorded(t *testing.T) {
	s, st := badWebhookServer(t)
	r := newReceiver(t, nil)
	h := s.addHook("a", r.URL, proto.EventSandboxPaused)
	b, err := json.Marshal(proto.NodeEvents{Events: []proto.NodeEvent{{ID: "evt_1", SandboxID: "sb1", Type: proto.EventSandboxPaused, At: time.Now()}}})
	if err != nil {
		t.Fatal(err)
	}
	send := func(want int, body string) {
		t.Helper()
		if rec := s.nodeCall("POST", "n1/events", "node-token-1", body, ""); rec.Code != want || containsAny(rec.Body.String(), "chaos") {
			t.Errorf("events: %d %s, want %d", rec.Code, rec.Body, want)
		}
	}
	for _, method := range []string{"GetSandbox", "AddDeliveries"} {
		st.breaks(method, 1)
		send(503, string(b))
		st.mend()
	}
	send(400, "{")
	send(204, string(b))
	send(204, string(b))
	s.delivery("a", h.ID, "delivered")
	if got := r.wait(t, 1); len(got) != 1 || got[0].id != "evt_1" {
		t.Errorf("got %+v", got)
	}
}

// A store that fails while a delivery is due only delays it.
func TestDeliveryOutlivesAStoreFailure(t *testing.T) {
	for _, method := range []string{"DueDeliveries", "ClaimDelivery"} {
		t.Run(method, func(t *testing.T) {
			s, st := badWebhookServer(t)
			r := newReceiver(t, nil)
			h := s.addHook("a", r.URL)
			st.breaks(method, 1)
			s.want(202, "a", "POST", "/v1/webhooks/"+h.ID+"/test", "")
			eventually(t, "the store is asked", func() bool { return st.called(method) > 0 })
			st.mend()
			s.kickWebhooks()
			s.delivery("a", h.ID, "delivered")
			if n := len(r.wait(t, 1)); n != 1 {
				t.Errorf("%d requests", n)
			}
		})
	}
}

func TestRetryDeliveryFailures(t *testing.T) {
	s, st := badWebhookServer(t)
	r := newReceiver(t, nil)
	h := s.addHook("a", r.URL)
	s.want(202, "a", "POST", "/v1/webhooks/"+h.ID+"/test", "")
	d := s.delivery("a", h.ID, "delivered")
	path := "/v1/webhooks/" + h.ID + "/deliveries/" + d.ID + "/retry"
	st.breaks("RetryDelivery", 1)
	s.wantFailure(503, "a", "POST", path, "")
	st.on("RetryDelivery", func(int) error { return store.ErrConflict })
	if got := s.want(409, "a", "POST", path, ""); !strings.Contains(got, "still on its way") {
		t.Error(got)
	}
	st.mend()
	s.want(404, "a", "POST", "/v1/webhooks/"+h.ID+"/deliveries/none/retry", "")
	if n := len(r.wait(t, 1)); n != 1 {
		t.Errorf("a refused retry went out: %d requests", n)
	}
	s.want(202, "a", "POST", path, "")
	r.wait(t, 2)
}

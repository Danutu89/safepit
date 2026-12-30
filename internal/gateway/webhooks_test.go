package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// hookGot is a request that a webhook got.
type hookGot struct {
	id, at, sig string
	event       proto.Event
	body        string
}

// receiver is the server of a webhook. answer, when set, gives the status.
type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	got    []hookGot
	answer func(hookGot) int
}

func newReceiver(t *testing.T, answer func(hookGot) int) *receiver {
	r := &receiver{answer: answer}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		g := hookGot{id: req.Header.Get("webhook-id"), at: req.Header.Get("webhook-timestamp"), sig: req.Header.Get("webhook-signature"), body: string(b)}
		if err := json.Unmarshal(b, &g.event); err != nil || req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s with %q: %v", req.Method, b, err)
		}
		r.mu.Lock()
		r.got = append(r.got, g)
		r.mu.Unlock()
		if answer != nil {
			w.WriteHeader(answer(g))
		}
	}))
	t.Cleanup(r.Close)
	return r
}

// wait returns what the receiver got, once there are n requests.
func (r *receiver) wait(t *testing.T, n int) []hookGot {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		r.mu.Lock()
		got := slices.Clone(r.got)
		r.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(end) {
			t.Fatalf("%d requests came, want %d: %+v", len(got), n, got)
		}
	}
}

// quickRetries makes the pauses between attempts short, for servers started
// after it.
func quickRetries(t *testing.T, pauses ...time.Duration) {
	old := webhookPauses
	webhookPauses = pauses
	t.Cleanup(func() { webhookPauses = old })
}

func webhookServer(t *testing.T) *testServer {
	return newTestServer(t, store.NewMemory(), func(c *Config) { c.WebhooksAnywhere = true })
}

func decode[T any](t testing.TB, body string) (v T) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return v
}

func (s *testServer) addHook(owner, url string, events ...string) proto.Webhook {
	s.t.Helper()
	b, _ := json.Marshal(proto.CreateWebhookRequest{URL: url, Events: events})
	return decode[proto.Webhook](s.t, s.want(http.StatusCreated, owner, "POST", "/v1/webhooks", string(b)))
}

// delivered waits for the newest delivery of a webhook to end in state.
func (s *testServer) delivery(owner, hook, state string) proto.WebhookDelivery {
	s.t.Helper()
	var l []proto.WebhookDelivery
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		l = decode[[]proto.WebhookDelivery](s.t, s.want(http.StatusOK, owner, "GET", "/v1/webhooks/"+hook+"/deliveries", ""))
		if len(l) > 0 && l[0].State == state {
			return l[0]
		}
	}
	s.t.Fatalf("deliveries of %s: %+v, want the newest %s", hook, l, state)
	return proto.WebhookDelivery{}
}

// signedBy checks a signature as the documentation of Standard Webhooks says,
// not with the code that made it.
func signedBy(secret string, g hookGot) bool {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s.%s.%s", g.id, g.at, g.body)
	return slices.Contains(strings.Split(g.sig, " "), "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}

// The example of the Standard Webhooks specification.
func TestWebhookSignatureExample(t *testing.T) {
	got, err := signWebhook("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "msg_p5jXN8AQM9LWM0D4loKWxJek", "1614265330", `{"test": 2432232314}`)
	if want := "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="; err != nil || got != want {
		t.Errorf("%q (%v), want %q", got, err, want)
	}
}

func TestWebhookRequests(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	h := s.addHook("a", "https://hooks.example.com/x?k=v", "sandbox.lost", "sandbox.created", "sandbox.lost")
	if !strings.HasPrefix(h.ID, "wh") || !strings.HasPrefix(h.Secret, "whsec_") || !slices.Equal(h.Events, []string{"sandbox.created", "sandbox.lost"}) || h.Disabled {
		t.Fatalf("created: %+v", h)
	}
	path := "/v1/webhooks/" + h.ID
	for _, body := range []string{s.want(200, "a", "GET", path, ""), s.want(200, "a", "GET", "/v1/webhooks", ""), s.want(200, "a", "PATCH", path, `{"description":"d"}`)} {
		if strings.Contains(body, "whsec_") || strings.Contains(body, `"secret"`) {
			t.Errorf("the secret is shown again: %s", body)
		}
	}
	if stored, _ := s.cfg.Store.GetWebhook(t.Context(), h.ID); strings.Contains(stored.Secret, strings.TrimPrefix(h.Secret, "whsec_")) {
		t.Error("the secret is in the store in clear")
	}
	got := decode[proto.Webhook](t, s.want(200, "a", "PATCH", path, `{"disabled":true,"events":[]}`))
	if !got.Disabled || len(got.Events) != 0 || got.URL != h.URL || got.Description != "d" {
		t.Errorf("changed: %+v", got)
	}
	s.want(http.StatusConflict, "a", "POST", path+"/test", "")

	for _, body := range []string{
		`{}`, `{"url":"x"}`, `{"url":"http://hooks.example.com"}`, `{"url":"ftp://hooks.example.com"}`, `{"url":"https://"}`,
		`{"url":"https://u:p@hooks.example.com"}`, `{"url":"https://hooks.example.com/#x"}`,
		`{"url":"https://hooks.example.com","events":["sandbox.nothing"]}`, `{"url":"https://hooks.example.com","events":["webhook.test"]}`,
		`{"url":"https://hooks.example.com/` + strings.Repeat("a", 2048) + `"}`,
		`{"url":"https://localhost/x"}`, `{"url":"https://a.localhost."}`, `{"url":"https://127.0.0.1"}`, `{"url":"https://10.1.2.3:8443"}`,
		`{"url":"https://169.254.169.254/latest"}`, `{"url":"https://[::1]"}`, `{"url":"https://[::ffff:192.168.0.1]"}`, `{"url":"https://[fd00::1]"}`,
		`{"url":"https://0.0.0.0"}`, `{"url":"https://100.64.0.1"}`, `{"url":"https://[64:ff9b::7f00:1]"}`,
	} {
		s.want(http.StatusBadRequest, "a", "POST", "/v1/webhooks", body)
		if strings.HasPrefix(body, `{"url"`) {
			s.want(http.StatusBadRequest, "a", "PATCH", path, body)
		}
	}

	for _, c := range [][2]string{{"GET", ""}, {"PATCH", ""}, {"DELETE", ""}, {"POST", "/rotate"}, {"POST", "/test"}, {"GET", "/deliveries"}, {"POST", "/deliveries/x/retry"}} {
		s.want(http.StatusNotFound, "b", c[0], path+c[1], "{}")
	}
	if l := s.want(200, "b", "GET", "/v1/webhooks", ""); strings.TrimSpace(l) != "[]" {
		t.Errorf("another owner lists %s", l)
	}
	for range maxWebhooks - 1 {
		s.addHook("a", "https://hooks.example.com")
	}
	s.want(http.StatusConflict, "a", "POST", "/v1/webhooks", `{"url":"https://hooks.example.com"}`)
	s.want(http.StatusNoContent, "a", "DELETE", path, "")
	s.want(http.StatusNotFound, "a", "GET", path, "")
}

func TestWebhookTestEventAndRotation(t *testing.T) {
	s := webhookServer(t)
	r := newReceiver(t, nil)
	h := s.addHook("a", r.URL, "sandbox.lost")
	path := "/v1/webhooks/" + h.ID
	d := decode[proto.WebhookDelivery](t, s.want(http.StatusAccepted, "a", "POST", path+"/test", ""))
	got := r.wait(t, 1)[0]
	if got.id != d.EventID || got.event.ID != d.EventID || got.event.Type != "webhook.test" || !signedBy(h.Secret, got) || strings.Contains(got.sig, " ") {
		t.Errorf("got %+v of %+v", got, d)
	}
	if at, err := strconv.ParseInt(got.at, 10, 64); err != nil || time.Since(time.Unix(at, 0)).Abs() > time.Minute {
		t.Errorf("timestamp %q", got.at)
	}
	if d = s.delivery("a", h.ID, "delivered"); d.Status != 200 || d.Attempts != 1 || d.DoneAt == nil || d.Error != "" || d.NextAttemptAt != nil {
		t.Errorf("delivery: %+v", d)
	}

	rotated := decode[proto.Webhook](t, s.want(200, "a", "POST", path+"/rotate", ""))
	if left := time.Until(*rotated.PreviousSecretExpiresAt); rotated.Secret == h.Secret || left > 24*time.Hour || left < 23*time.Hour {
		t.Fatalf("rotated: %+v", rotated)
	}
	s.want(http.StatusAccepted, "a", "POST", path+"/test", "")
	got = r.wait(t, 2)[1]
	if !signedBy(h.Secret, got) || !signedBy(rotated.Secret, got) || len(strings.Split(got.sig, " ")) != 2 {
		t.Errorf("in the day after a rotation: %q", got.sig)
	}
	stored, _ := s.cfg.Store.GetWebhook(t.Context(), h.ID)
	for at, both := range map[time.Duration]bool{23 * time.Hour: true, 25 * time.Hour: false} {
		sig, err := s.webhookSignatures(stored, "evt_1", time.Now().Add(at), "{}")
		if err != nil || (len(strings.Split(sig, " ")) == 2) != both {
			t.Errorf("%s after a rotation: %q (%v)", at, sig, err)
		}
	}
	again := decode[proto.Webhook](t, s.want(200, "a", "POST", path+"/rotate", ""))
	s.want(http.StatusAccepted, "a", "POST", path+"/test", "")
	got = r.wait(t, 3)[2]
	if signedBy(h.Secret, got) || !signedBy(rotated.Secret, got) || !signedBy(again.Secret, got) {
		t.Errorf("after a second rotation: %q", got.sig)
	}
}

// The events about one sandbox arrive in order, each tried again until it is
// taken, while those of others go on.
func TestWebhookOrder(t *testing.T) {
	quickRetries(t, time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond)
	s := webhookServer(t)
	var n atomic.Int32
	r := newReceiver(t, func(hookGot) int { return []int{500, 200, 302}[n.Add(1)%3] })
	s.addHook("a", r.URL)
	const boxes, each = 8, 12
	var wg sync.WaitGroup
	for b := range boxes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				s.emit(t.Context(), store.Sandbox{ID: fmt.Sprintf("sb%d", b), OwnerID: "a"}, newEvent(t.Context(), proto.EventSandboxPaused, strconv.Itoa(i)))
			}
		}()
	}
	wg.Wait()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		due, _ := s.cfg.Store.DueDeliveries(t.Context(), time.Now().Add(time.Hour), 100)
		if len(due) == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d sandboxes still have something on the way", len(due))
		}
	}
	last, ids := map[string]int{}, map[string]string{}
	for _, g := range r.wait(t, boxes*each) {
		i, _ := strconv.Atoi(g.event.Data.Reason)
		if want := last[g.event.Data.SandboxID]; i != want && i != want+1 && !(want == 0 && i == 0) {
			t.Fatalf("%s: event %d after %d", g.event.Data.SandboxID, i, want)
		}
		last[g.event.Data.SandboxID] = i
		k := g.event.Data.SandboxID + g.event.Data.Reason
		if ids[k] != "" && ids[k] != g.id {
			t.Errorf("another attempt has another webhook-id: %s, %s", ids[k], g.id)
		}
		ids[k] = g.id
	}
	if len(ids) != boxes*each {
		t.Errorf("%d events came, want %d", len(ids), boxes*each)
	}
}

func TestWebhookGivenUpAndRetried(t *testing.T) {
	quickRetries(t, time.Millisecond, time.Millisecond)
	s := webhookServer(t)
	var status atomic.Int32
	status.Store(503)
	r := newReceiver(t, func(hookGot) int { return int(status.Load()) })
	h := s.addHook("a", r.URL)
	s.want(http.StatusAccepted, "a", "POST", "/v1/webhooks/"+h.ID+"/test", "")
	d := s.delivery("a", h.ID, "failed")
	if d.Attempts != 3 || d.Status != 503 || d.Error != "http 503" || d.DoneAt == nil {
		t.Errorf("given up: %+v", d)
	}
	path := "/v1/webhooks/" + h.ID + "/deliveries/"
	s.want(http.StatusNotFound, "a", "POST", path+"dlv_none/retry", "")
	status.Store(204)
	s.want(http.StatusAccepted, "a", "POST", path+d.ID+"/retry", "")
	if d = s.delivery("a", h.ID, "delivered"); d.Attempts != 1 || d.Status != 204 {
		t.Errorf("after a retry: %+v", d)
	}
	got := r.wait(t, 4)
	if got[3].id != got[0].id {
		t.Errorf("a retry has another webhook-id: %s, %s", got[0].id, got[3].id)
	}
	// One that arrived can be sent again as well.
	s.want(http.StatusAccepted, "a", "POST", path+d.ID+"/retry", "")
	r.wait(t, 5)
}

func TestWebhookTimeoutAndPages(t *testing.T) {
	quickRetries(t)
	s := webhookServer(t)
	s.hookClient.Timeout = 50 * time.Millisecond
	hang := make(chan struct{})
	r := newReceiver(t, func(hookGot) int { <-hang; return 200 })
	defer close(hang)
	h := s.addHook("a", r.URL)
	path := "/v1/webhooks/" + h.ID
	for range 5 {
		s.want(http.StatusAccepted, "a", "POST", path+"/test", "")
	}
	if d := s.delivery("a", h.ID, "failed"); !strings.Contains(d.Error, "no answer") || d.Status != 0 {
		t.Errorf("hanging: %+v", d)
	}
	seen, cursor := map[string]bool{}, ""
	for range 3 {
		rec := s.call(t.Context(), "a", "GET", path+"/deliveries?limit=2&cursor="+cursor, "")
		for _, d := range decode[[]proto.WebhookDelivery](t, rec.Body.String()) {
			seen[d.ID] = true
		}
		cursor = rec.Header().Get(proto.HeaderNextCursor)
	}
	if len(seen) != 5 || cursor != "" {
		t.Errorf("pages: %d deliveries, then cursor %q", len(seen), cursor)
	}
	s.want(http.StatusBadRequest, "a", "GET", path+"/deliveries?limit=0", "")
	s.want(http.StatusBadRequest, "a", "GET", path+"/deliveries?cursor=x", "")
}

// A webhook never reaches a private address: not by a name that resolves to one,
// a row changed behind the API, a redirect, or a proxy of the environment.
func TestWebhookSSRF(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	reached := make(chan string, 10)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			reached <- c.RemoteAddr().String()
			c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	t.Setenv("HTTPS_PROXY", "http://"+ln.Addr().String())
	t.Setenv("HTTP_PROXY", "http://"+ln.Addr().String())

	hc := newWebhookClient(false)
	for _, u := range []string{"http://localhost:" + port, "https://localhost:" + port, "http://127.0.0.1:" + port, "http://[::ffff:127.0.0.1]:" + port, "http://0.0.0.0:" + port} {
		resp, err := hc.Get(u)
		if err == nil {
			resp.Body.Close()
		}
		if !errors.Is(err, errNotPublic) {
			t.Errorf("%s: %v", u, err)
		}
	}

	quickRetries(t)
	s := newTestServer(t, store.NewMemory(), nil)
	h := s.addHook("a", "https://hooks.example.com")
	stored, _ := s.cfg.Store.GetWebhook(t.Context(), h.ID)
	stored.URL = "https://127.0.0.1:" + port
	if err := s.cfg.Store.UpdateWebhook(t.Context(), stored); err != nil {
		t.Fatal(err)
	}
	s.want(http.StatusAccepted, "a", "POST", "/v1/webhooks/"+h.ID+"/test", "")
	if d := s.delivery("a", h.ID, "failed"); !strings.Contains(d.Error, "public") || d.Status != 0 {
		t.Errorf("delivery: %+v", d)
	}

	// Where private addresses are allowed, a redirect is still not followed.
	s = webhookServer(t)
	from := httptest.NewServer(http.RedirectHandler("http://"+ln.Addr().String(), http.StatusTemporaryRedirect))
	defer from.Close()
	h = s.addHook("a", from.URL)
	s.want(http.StatusAccepted, "a", "POST", "/v1/webhooks/"+h.ID+"/test", "")
	if d := s.delivery("a", h.ID, "failed"); d.Status != http.StatusTemporaryRedirect {
		t.Errorf("redirected: %+v", d)
	}
	select {
	case who := <-reached:
		t.Errorf("a private address was reached from %s", who)
	default:
	}
}

// restrict gives the key of owner a policy, and returns another, free one.
func (s *testServer) restrict(owner string) {
	s.t.Helper()
	free, err := s.CreateAPIKey(context.Background(), owner, "free")
	if err != nil {
		s.t.Fatal(err)
	}
	policy, err := EncodeKeyPolicy(&proto.KeyPolicy{MaxConcurrent: 5})
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.cfg.Store.SetAPIKeyPolicy(context.Background(), s.keyID(owner), policy); err != nil {
		s.t.Fatal(err)
	}
	s.keys[owner+"-free"] = free
}

func TestWebhooksOfARestrictedKey(t *testing.T) {
	s := webhookServer(t)
	s.restrict("a")
	r, all := newReceiver(t, nil), newReceiver(t, nil)
	mine := s.addHook("a", r.URL)
	other := s.addHook("a-free", all.URL)
	s.want(http.StatusNotFound, "a", "GET", "/v1/webhooks/"+other.ID, "")
	s.want(http.StatusOK, "a-free", "GET", "/v1/webhooks/"+mine.ID, "")
	if l := decode[[]proto.Webhook](t, s.want(200, "a", "GET", "/v1/webhooks", "")); len(l) != 1 || l[0].ID != mine.ID {
		t.Errorf("the restricted key lists %+v", l)
	}
	s.emit(t.Context(), store.Sandbox{ID: "sb1", OwnerID: "a", APIKeyID: "another"}, newEvent(t.Context(), proto.EventSandboxLost, ""))
	s.emit(t.Context(), store.Sandbox{ID: "sb2", OwnerID: "a", APIKeyID: s.keyID("a")}, newEvent(t.Context(), proto.EventSandboxLost, ""))
	s.emit(t.Context(), store.Sandbox{ID: "sb3", OwnerID: "b"}, newEvent(t.Context(), proto.EventSandboxLost, ""))
	all.wait(t, 2)
	if got := r.wait(t, 1); len(got) != 1 || got[0].event.Data.SandboxID != "sb2" {
		t.Errorf("the restricted key's webhook got %+v", got)
	}
}

// What a node says about sandboxes reaches the webhooks once, and only about its
// own.
func TestNodeEvents(t *testing.T) {
	s := webhookServer(t)
	node := s.addNode(http.NotFoundHandler())
	_ = node
	s.addSandbox("sb1", "a")
	if err := s.cfg.Store.CreateSandbox(t.Context(), store.Sandbox{ID: "sb2", OwnerID: "a", TemplateID: "base", NodeID: "n2", State: proto.StateRunning}); err != nil {
		t.Fatal(err)
	}
	r := newReceiver(t, nil)
	h := s.addHook("a", r.URL, proto.EventSandboxPaused, proto.EventSandboxError)

	post := func(token string, want int, evs ...proto.NodeEvent) {
		t.Helper()
		b, _ := json.Marshal(proto.NodeEvents{Events: evs})
		req := httptest.NewRequest("POST", "http://api.test.local/internal/v1/nodes/n1/events", strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("events: %d %s, want %d", rec.Code, rec.Body, want)
		}
	}
	at := time.Now().Add(-time.Second)
	paused := proto.NodeEvent{ID: "evt_1a", SandboxID: "sb1", Type: proto.EventSandboxPaused, Reason: "idle", At: at}
	post("", http.StatusNotFound, paused)
	post("wrong", http.StatusNotFound, paused)
	post("node-token-1", http.StatusNoContent,
		paused,
		paused, // sent twice
		proto.NodeEvent{ID: "evt_2", SandboxID: "sb2", Type: proto.EventSandboxPaused, At: at},               // of another node
		proto.NodeEvent{ID: "evt_3", SandboxID: "sbnone", Type: proto.EventSandboxPaused, At: at},            // of nobody
		proto.NodeEvent{ID: "evt_4", SandboxID: "sb1", Type: proto.EventSandboxDeleted, At: at},              // not a node's to say
		proto.NodeEvent{ID: "evt_5\r\nx: y", SandboxID: "sb1", Type: proto.EventSandboxPaused, At: at},       // not an id
		proto.NodeEvent{ID: "evt_6", SandboxID: "sb1", Type: proto.EventSandboxStarted, At: at},              // not asked for
		proto.NodeEvent{ID: "evt_7", SandboxID: "sb1", Type: proto.EventSandboxError, Reason: "x\n", At: at}, // the last
	)
	post("node-token-1", http.StatusNoContent, paused) // the answer was lost
	post("node-token-1", http.StatusBadRequest, make([]proto.NodeEvent, proto.MaxNodeEvents+1)...)
	got := r.wait(t, 2)
	s.delivery("a", h.ID, "delivered")
	if len(got) != 2 || got[0].id != "evt_1a" || got[0].event.Data.Reason != "idle" || got[0].event.Data.State != "paused" || !got[0].event.Timestamp.Equal(at) ||
		got[1].id != "evt_7" || got[1].event.Data.Reason != "x" {
		t.Errorf("got %+v", got)
	}
}

// Disabled, a webhook gets nothing new, and what was on its way waits.
func TestDisabledWebhook(t *testing.T) {
	quickRetries(t, time.Millisecond, time.Hour)
	s := webhookServer(t)
	r := newReceiver(t, nil)
	h := s.addHook("a", r.URL)
	s.want(200, "a", "PATCH", "/v1/webhooks/"+h.ID, `{"disabled":true}`)
	sb := store.Sandbox{ID: "sb1", OwnerID: "a"}
	s.emit(t.Context(), sb, newEvent(t.Context(), proto.EventSandboxPaused, "1"))
	d, err := newDelivery(store.Webhook{ID: h.ID}, proto.Event{ID: "evt_1", Type: proto.EventSandboxPaused}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.Store.AddDeliveries(t.Context(), []store.Delivery{d}); err != nil {
		t.Fatal(err)
	}
	s.kickWebhooks()
	time.Sleep(50 * time.Millisecond)
	if got := r.wait(t, 0); len(got) != 0 {
		t.Fatalf("a disabled webhook got %+v", got)
	}
	s.want(200, "a", "PATCH", "/v1/webhooks/"+h.ID, `{"disabled":false}`)
	if got := r.wait(t, 1); got[0].id != "evt_1" {
		t.Errorf("got %+v", got)
	}
}

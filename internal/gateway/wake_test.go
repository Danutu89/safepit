package gateway

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// wakeNode is a node that writes down the wakes it is asked for and holds
// them until release is closed; fail makes them fail.
type wakeNode struct {
	mu      sync.Mutex
	wakes   []string // "id asked" or "id guessed", in the order they came
	gone    []bool   // whether the gateway gave up on each one before its answer
	release chan struct{}
	opened  sync.Once
	fail    bool
	done    chan struct{} // gets one value per wake answered
}

func newWakeNode() *wakeNode {
	return &wakeNode{release: make(chan struct{}), done: make(chan struct{}, 64)}
}

func (n *wakeNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, _ := strings.CutPrefix(r.URL.Path, "/internal/v1/sandboxes/")
	id, op, _ := strings.Cut(path, "/")
	if op != "wake-ahead" {
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: id, State: proto.StateRunning, Runtime: "local"})
		return
	}
	how := "guessed"
	if r.URL.Query().Get("asked") == "1" {
		how = "asked"
	}
	n.mu.Lock()
	n.wakes = append(n.wakes, id+" "+how)
	i := len(n.gone)
	n.gone = append(n.gone, false)
	n.mu.Unlock()
	<-n.release
	n.mu.Lock()
	n.gone[i] = r.Context().Err() != nil
	fail := n.fail
	n.mu.Unlock()
	if fail {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "no"})
	} else {
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: id, State: proto.StateRunning, Runtime: "local"})
	}
	n.done <- struct{}{}
}

// open lets the wakes held, and those to come, answer.
func (n *wakeNode) open() { n.opened.Do(func() { close(n.release) }) }

func (n *wakeNode) got() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.wakes...)
}

// waitWakes waits, bounded, until the node was asked for want wakes.
func (n *wakeNode) waitWakes(t *testing.T, want int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(n.got()) < want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	got := n.got()
	if len(got) != want {
		t.Fatalf("the node was asked for %d wakes, want %d: %v", len(got), want, got)
	}
	return got
}

// waitDone waits, bounded, for one wake to be answered.
func (n *wakeNode) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-n.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the wake was not answered")
	}
}

func wakeServer(t *testing.T, mod func(*Config)) (*testServer, *wakeNode) {
	t.Helper()
	s := newTestServer(t, store.NewMemory(), mod)
	n := newWakeNode()
	s.addNode(n)
	t.Cleanup(n.open) // before the node closes: it waits for what it serves
	s.addSandbox("sb1", "a")
	return s, n
}

// POST /wake answers before the sandbox is awake, and many of them at once,
// while one is under way, ask the node once. The client may leave at once:
// the wake goes on.
func TestWakeAnswersAtOnce(t *testing.T) {
	s, n := wakeServer(t, nil)
	for range 8 {
		ctx, cancel := context.WithCancel(t.Context())
		rec := s.call(ctx, "a", "POST", "/v1/sandboxes/sb1/wake", "")
		cancel()
		if rec.Code != http.StatusAccepted {
			t.Fatalf("wake: %d %s", rec.Code, rec.Body)
		}
	}
	n.waitWakes(t, 1)
	time.Sleep(20 * time.Millisecond) // a second one would be there by now
	n.waitWakes(t, 1)
	n.open()
	n.waitDone(t)
	n.mu.Lock()
	gone := n.gone[0]
	n.mu.Unlock()
	if gone {
		t.Error("the wake was given up when its client left")
	}

	// Once it is over, the next one goes to the node again: the node knows
	// whether there is anything left to do.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes/sb1/wake", ""); rec.Code != http.StatusAccepted {
			t.Fatalf("wake: %d %s", rec.Code, rec.Body)
		}
		if len(n.got()) == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := n.waitWakes(t, 2); got[1] != "sb1 asked" {
		t.Errorf("wakes: %v", got)
	}
}

// Only those who may run a command in it: not another owner, not a
// restricted key that didn't make it, and not a token of its MCP endpoint.
// Nothing is billed, and the record is not touched.
func TestWakeRights(t *testing.T) {
	s, n := wakeServer(t, nil)
	s.addKey("restricted", &proto.KeyPolicy{}, "")
	s.addKey("bound", nil, "sb1")
	n.open()
	for key, code := range map[string]int{"b": http.StatusNotFound, "restricted": http.StatusNotFound, "bound": http.StatusForbidden, "nobody": http.StatusUnauthorized} {
		if rec := s.call(t.Context(), key, "POST", "/v1/sandboxes/sb1/wake", ""); rec.Code != code {
			t.Errorf("as %s: %d %s, want %d", key, rec.Code, rec.Body, code)
		}
	}
	s.want(http.StatusNotFound, "a", "POST", "/v1/sandboxes/sbnone/wake", "")
	s.want(http.StatusAccepted, "a", "POST", "/v1/sandboxes/sb1/wake", "")
	n.waitDone(t)
	if got := n.got(); len(got) != 1 {
		t.Errorf("wakes: %v", got)
	}
	if kinds := s.usageKinds("sb1"); len(kinds) != 0 {
		t.Errorf("usage: %v", kinds)
	}
	if sb, err := s.cfg.Store.GetSandbox(t.Context(), "sb1"); err != nil || sb.State != proto.StateRunning {
		t.Errorf("record: %+v %v", sb, err)
	}
}

// A wake counts against the rate limit of its key like any request.
func TestWakeRateLimit(t *testing.T) {
	s, n := wakeServer(t, func(c *Config) { c.RateLimit, c.RateBurst = 0.001, 1 })
	n.open()
	s.want(http.StatusAccepted, "a", "POST", "/v1/sandboxes/sb1/wake", "")
	n.waitDone(t)
	s.want(http.StatusTooManyRequests, "a", "POST", "/v1/sandboxes/sb1/wake", "")
	if got := n.got(); len(got) != 1 {
		t.Errorf("wakes: %v", got)
	}
}

// A failed wake doesn't stay in the way: the next one asks again, and the
// call after it works.
func TestWakeAfterAFailedOne(t *testing.T) {
	s, n := wakeServer(t, nil)
	n.fail = true
	n.open()
	s.want(http.StatusAccepted, "a", "POST", "/v1/sandboxes/sb1/wake", "")
	n.waitDone(t)
	n.mu.Lock()
	n.fail = false
	n.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for len(n.got()) < 2 && time.Now().Before(deadline) {
		s.want(http.StatusAccepted, "a", "POST", "/v1/sandboxes/sb1/wake", "")
		time.Sleep(2 * time.Millisecond)
	}
	n.waitWakes(t, 2)
	s.want(http.StatusOK, "a", "GET", "/v1/sandboxes/sb1/status", "")
}

// Opening a session on the MCP endpoint of one sandbox wakes it as a guess;
// listing its tools, and the endpoint of all sandboxes, do not.
func TestMCPSessionWakesItsSandbox(t *testing.T) {
	s, n := wakeServer(t, nil)
	s.addKey("bound", nil, "sb1")
	n.open()
	const legacy = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`
	for _, req := range [][2]string{{"/mcp", legacy}, {"/mcp/sb1", listTools}} {
		s.want(http.StatusOK, "a", "POST", req[0], req[1])
	}
	time.Sleep(20 * time.Millisecond) // a wake would be on its way by now
	if got := n.got(); len(got) != 0 {
		t.Fatalf("wakes without a session: %v", got)
	}

	s.want(http.StatusOK, "bound", "POST", "/mcp/sb1", legacy)
	n.waitDone(t)
	// Another sandbox: the wake of sb1 may still be leaving the gateway, and
	// one that comes meanwhile is the same wake.
	s.addSandbox("sb2", "a")
	if a := s.mcp("/mcp/sb2", mcpReq{method: "server/discover"}); a.status != http.StatusOK || a.Error != nil {
		t.Fatalf("server/discover: %d %s", a.status, a.body)
	}
	n.waitDone(t)
	if got := n.got(); len(got) != 2 || got[0] != "sb1 guessed" || got[1] != "sb2 guessed" {
		t.Errorf("wakes: %v", got)
	}
	if kinds := s.usageKinds("sb1"); len(kinds) != 0 {
		t.Errorf("usage: %v", kinds)
	}
}

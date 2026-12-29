package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// waits are the events the node has to send, as "sandbox type actor".
func (n *Node) waits() string {
	evs, _ := n.events.next()
	var out []string
	for _, ev := range evs {
		out = append(out, strings.TrimSpace(ev.SandboxID+" "+strings.TrimPrefix(ev.Type, "sandbox.")+" "+ev.Actor))
	}
	return strings.Join(out, ", ")
}

// What a node did and could not tell is there after a crash and a restart.
func TestEventsOutliveTheNode(t *testing.T) {
	disk := newHostDisk(t)
	n, _, _ := disk.start(t, Config{})
	createWithSecrets(t, n, "sb1")
	file := filepath.Join(disk.state, "events.jsonl")
	if _, err := os.Stat(file); err == nil {
		t.Fatal("a file without events")
	}
	hibernate(t, n, "sb1")
	const all = "sb1 paused, sb1 stopped"
	if got := n.waits(); got != all {
		t.Fatalf("%q", got)
	}
	evs, _ := n.events.next()
	// Cut short in the middle of the next one.
	disk = disk.crashed(t)
	file = filepath.Join(disk.state, "events.jsonl")
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(f, `{"id":"evt_x","sandbox`)
	f.Close()

	n2, _, _ := disk.start(t, Config{})
	again, _ := n2.events.next()
	if n2.waits() != all || again[0].ID != evs[0].ID || !again[1].At.Equal(evs[1].At) {
		t.Fatalf("%+v, want %+v", again, evs)
	}
	if n2.states() != nil {
		t.Error("it says what the states are before it told how they came to be")
	}
	n2.events.sent(again[1].ID)
	if b, err := os.ReadFile(file); err != nil || len(b) != 0 {
		t.Errorf("%q %v: what was sent is still there", b, err)
	}
	if got := n2.states(); got["sb1"] != proto.StateHibernated {
		t.Errorf("%v", got)
	}
	if _, err := n2.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if err := n2.Close(); err != nil {
		t.Fatal(err)
	}
	n3, _, _ := disk.start(t, Config{})
	if got := n3.waits(); !strings.HasPrefix(got, "sb1 started") {
		t.Errorf("%q", got)
	}
}

// A disk that can't be written costs no event while the node runs, and is used
// again once it can.
func TestEventsWithoutADisk(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	var log strings.Builder
	q := &events{more: make(chan struct{}, 1)}
	q.open(filepath.Join(dir, "events.jsonl"), slog.New(slog.NewTextHandler(&log, nil)))
	add := func(id string) {
		q.waiting = append(q.waiting, proto.NodeEvent{ID: id})
		q.append(proto.NodeEvent{ID: id})
	}
	add("evt_1")
	add("evt_2")
	if evs, _ := q.next(); len(evs) != 2 || strings.Count(log.String(), "level=ERROR") != 1 {
		t.Fatalf("%v %s", evs, log.String())
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	add("evt_3")
	read := func() (ids string) {
		var again events
		again.more = make(chan struct{}, 1)
		again.open(q.path, slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer again.end()
		for _, ev := range again.waiting {
			ids += ev.ID + " "
		}
		return ids
	}
	if got := read(); got != "evt_1 evt_2 evt_3 " {
		t.Fatalf("%q", got)
	}

	// The file doesn't grow for ever while there is always one that waits.
	q.rewrite() // read made another file
	for i := range 5 * rewriteAfter {
		add(fmt.Sprintf("evt_n%d", i))
		q.sent(q.waiting[len(q.waiting)-2].ID)
	}
	b, err := os.ReadFile(q.path)
	if err != nil || strings.Count(string(b), "\n") > rewriteAfter+10 {
		t.Fatalf("%d lines, %v", strings.Count(string(b), "\n"), err)
	}
	if got := read(); !strings.HasSuffix(got, fmt.Sprintf("evt_n%d ", 5*rewriteAfter-1)) {
		t.Fatalf("%q", got[max(0, len(got)-40):])
	}
}

// Whoever paused or woke a sandbox is in its event, and not in the request that
// the sandbox gets.
func TestEventsSayWhoDidIt(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	n.SetToken("tok")
	mustCreate(t, n, "sb1")
	srv := httptest.NewServer(n.Handler())
	defer srv.Close()
	for _, op := range []string{"pause", "resume"} {
		req, _ := http.NewRequestWithContext(context.Background(), "POST", srv.URL+"/internal/v1/sandboxes/sb1/"+op, nil)
		req.Header.Set(proto.HeaderNodeToken, "tok")
		req.Header.Set(proto.HeaderActor, "user_1")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if got := n.waits(); got != "sb1 paused user_1, sb1 started user_1" {
		t.Errorf("%q", got)
	}
	var seen string
	h := n.auth(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get(proto.HeaderActor) + r.Header.Get(proto.HeaderBy) + "/" + actorIn(r.Context()) + "/" + byIn(r.Context()).KeyID
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set(proto.HeaderNodeToken, "tok")
	req.Header.Set(proto.HeaderActor, "user_1")
	req.Header.Set(proto.HeaderBy, proto.ExecBy{KeyID: "key_1"}.Header())
	h.ServeHTTP(httptest.NewRecorder(), req)
	if seen != "/user_1/key_1" {
		t.Errorf("header and context: %q", seen)
	}
}

// The states leave out what is changing, and go with the heartbeat.
func TestStatesOfTheHeartbeat(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	mustCreate(t, n, "sb1")
	mustCreate(t, n, "sb2")
	e, err := n.lock("sb2")
	if err != nil {
		t.Fatal(err)
	}
	if got := n.states(); len(got) != 1 || got["sb1"] != proto.StateRunning {
		t.Errorf("%v", got)
	}
	e.op.Unlock()
	var hb proto.HeartbeatRequest
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&hb)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer gw.Close()
	if _, err := n.heartbeatOnce(t.Context(), JoinConfig{GatewayURL: gw.URL}); err != nil {
		t.Fatal(err)
	}
	if hb.States["sb2"] != proto.StateRunning || len(hb.States) != 2 {
		t.Errorf("%+v", hb)
	}
}

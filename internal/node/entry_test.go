package node

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// A node that is closed refuses what is new, also from a gateway that doesn't
// know the word, and goes on with what it has.
func TestClosedNodeTakesNothingNew(t *testing.T) {
	var closed atomic.Bool
	n, _ := newRoomNode(t, Config{Entry: func(string) Entry { return Entry{Closed: closed.Load(), PortMbps: 940} }})
	mustSized(t, n, "sb1", 256, 1)
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	closed.Store(true)
	if err := createSized(n, "sb2", 256, 1); !nodeFull(err) {
		t.Errorf("a create on a closed node: %v", err)
	}
	if _, err := n.Fork(t.Context(), "sb1", "sb3"); !nodeFull(err) {
		t.Errorf("a fork on a closed node: %v", err)
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Errorf("what it has: %v", err)
	}
	closed.Store(false)
	mustSized(t, n, "sb2", 256, 1)

	// What the test measured is the speed of the port, unless the operator says.
	if res := n.resources(); res.PortMbps != 940 {
		t.Errorf("port %d", res.PortMbps)
	}
	n.cfg.Resources.PortMbps = 2500
	if res := n.resources(); res.PortMbps != 2500 {
		t.Errorf("port %d, the operator said 2500", res.PortMbps)
	}
}

func TestClosedNodeSaysSo(t *testing.T) {
	said := make(chan string, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Closed bool `json:"closed"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, what, _ := strings.Cut(r.URL.Path, "/nodes/")
		if what == "register" {
			_ = json.NewEncoder(w).Encode(proto.RegisterNodeResponse{NodeToken: "spn_first", HeartbeatIntervalMs: 10})
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
		if what == "register" || strings.HasSuffix(what, "/heartbeat") {
			select {
			case said <- map[bool]string{true: "closed", false: "open"}[body.Closed]:
			default:
			}
		}
	}))
	defer srv.Close()
	var closed atomic.Bool
	closed.Store(true)
	n, _ := newHookNode(t, Config{Entry: func(string) Entry { return Entry{Closed: closed.Load()} }})
	if err := n.Join(t.Context(), JoinConfig{GatewayURL: srv.URL, JoinToken: "jointok", AdvertiseURL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"register", "heartbeat"} {
		if got := <-said; got != "closed" {
			t.Errorf("%s said %s", when, got)
		}
	}
	closed.Store(false)
	for end := time.After(10 * time.Second); ; {
		select {
		case got := <-said:
			if got == "open" {
				return
			}
		case <-end:
			t.Fatal("no heartbeat said that it is open")
		}
	}
}

package e2e

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func ownerIs(t *testing.T, h *haEnv, ch store.OwnerChange) {
	t.Helper()
	if _, err := h.a.Store.SetOwner(h.ctx, "o1", ch); err != nil { // as the admin API of any replica
		t.Fatal(err)
	}
}

// 33 commands at once through two replicas, of which 32 may be: one is refused,
// whichever it is, and terminals and tunnels count as they do.
func TestRequestsOfAnOwnerAtOnce(t *testing.T) {
	h := startHA(t, haOpts{})
	id := createSandbox(t, h.apiA)
	most := 32
	ownerIs(t, h, store.OwnerChange{Limits: &store.OwnerLimits{MaxRequests: &most}})
	exec := func(a *api, shell string) int {
		code, _ := a.doBody("POST", "/v1/sandboxes/"+id+"/exec", proto.ExecRequest{Shell: shell})
		return code
	}
	at := []*api{h.apiA, h.apiB}
	codes := make(chan int, 33)
	for i := range 33 {
		go func() { codes <- exec(at[i%2], "sleep 3") }()
	}
	var got []int
	for range 33 {
		got = append(got, <-codes)
	}
	slices.Sort(got)
	if want := append(slices.Repeat([]int{200}, 32), 429); !slices.Equal(got, want) {
		t.Fatalf("answers %v", got)
	}

	most = 2
	ownerIs(t, h, store.OwnerChange{Limits: &store.OwnerLimits{MaxRequests: &most}})
	p, err := h.apiA.openPTY(id, proto.PTYStartRequest{Shell: "read x"})
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := p.Run(func([]byte) error { return nil })
		ended <- err
	}()
	tun, err := h.apiB.openTunnel(id, hashServer(t))
	if err != nil {
		t.Fatal(err)
	}
	if code := exec(h.apiA, "true"); code != http.StatusTooManyRequests {
		var all []int // to tell a count that is wrong from a terminal that is gone
		select {
		case err := <-ended:
			t.Errorf("the terminal has ended: %v", err)
		default:
		}
		for range 3 {
			all = append(all, exec(h.apiA, "true"), exec(h.apiB, "true"))
		}
		t.Errorf("beside a terminal and a tunnel: %d, and then %v", code, all)
	}
	if text, failed := h.apiB.tool("/mcp/"+id, "exec", map[string]any{"command": "true"}); !failed || !strings.Contains(text, "at this moment") {
		t.Errorf("a tool: %v %s", failed, text)
	}
	tun.Close()
	waitFor(t, 5*time.Second, "room after the tunnel", func() bool { return exec(h.apiA, "true") == 200 })
}

// An owner that may start nothing: what runs goes on, what sleeps is not woken
// by anything, on both replicas and on the node itself.
func TestOwnerThatMayStartNothing(t *testing.T) {
	h := startHA(t, haOpts{})
	id := createSandbox(t, h.apiA)
	if err := h.apiA.sandbox(id).WriteFile(h.ctx, "/kept.txt", []byte("kept")); err != nil {
		t.Fatal(err)
	}
	why := proto.StartsBlocked{Code: "card_required", Message: "Add a card.", URL: "https://app.example.com/billing"}
	ownerIs(t, h, store.OwnerChange{StartsBlocked: &why})
	since := time.Now()
	waitFor(t, 10*time.Second, "the node told", func() bool {
		l, err := h.a.Store.ListGuardDue(h.ctx)
		return err == nil && len(l) == 0
	})
	t.Logf("the node knew after %s", time.Since(since).Round(time.Millisecond))
	if _, err := h.apiB.sandbox(id).ReadFile(h.ctx, "/kept.txt"); err != nil {
		t.Errorf("a call to what runs: %v", err)
	}
	if code := h.apiA.do("POST", "/v1/sandboxes/"+id+"/pause", nil, nil); code != 200 {
		t.Fatal(code)
	}
	for _, a := range []*api{h.apiA, h.apiB} {
		for _, c := range []struct {
			method, path string
			in           any
		}{
			{"POST", "/v1/sandboxes", proto.CreateSandboxRequest{}},
			{"POST", "/v1/sandboxes/" + id + "/exec", proto.ExecRequest{Shell: "true"}},
			{"POST", "/v1/sandboxes/" + id + "/resume", nil},
			{"POST", "/v1/sandboxes/" + id + "/fork", nil},
		} {
			code, b := a.doBody(c.method, c.path, c.in)
			var e proto.ErrorDetail
			if json.Unmarshal(b, &e) != nil || code != http.StatusForbidden || e.Code != why.Code || e.URL != why.URL || !strings.Contains(string(b), why.Message) {
				t.Errorf("%s %s: %d %s", c.method, c.path, code, b)
			}
		}
		if _, err := a.openPTY(id, proto.PTYStartRequest{Shell: "true"}); err == nil || !strings.Contains(err.Error(), why.Message) {
			t.Errorf("a terminal: %v", err)
		}
		if _, err := a.openTunnel(id, 80); err == nil || !strings.Contains(err.Error(), why.Message) {
			t.Errorf("a tunnel: %v", err)
		}
		if code, body := a.previewGet(id, "80", false); code != http.StatusForbidden || strings.Contains(body, "card") {
			t.Errorf("a preview: %d %s", code, body)
		}
	}
	if _, err := h.node.Resume(h.ctx, id); err == nil || err.Error() != why.Message {
		t.Errorf("the node itself: %v", err)
	}
	ownerIs(t, h, store.OwnerChange{StartsBlocked: &proto.StartsBlocked{}})
	if code := h.apiB.do("POST", "/v1/sandboxes/"+id+"/resume", nil, nil); code != 200 {
		t.Errorf("once it may start again: %d", code)
	}
	if b, err := h.apiB.sandbox(id).ReadFile(h.ctx, "/kept.txt"); err != nil || string(b) != "kept" {
		t.Errorf("its files: %q %v", b, err)
	}
}

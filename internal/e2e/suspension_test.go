package e2e

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// An owner suspended in the store (`sp owner suspend`): every replica closes
// what is open and refuses the rest, the node puts the sandboxes to sleep, and
// nothing wakes them until the owner is back. Then all is as it was.
func TestSuspendedOwner(t *testing.T) {
	h := startHA(t, haOpts{})
	owners := h.a.Store.(store.OwnerStore)
	stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer stream.Close()
	port, _ := strconv.Atoi(stream.URL[strings.LastIndex(stream.URL, ":")+1:])

	id := createSandbox(t, h.apiA)
	if err := h.apiA.sandbox(id).WriteFile(h.ctx, "/kept.txt", []byte("kept")); err != nil {
		t.Fatal(err)
	}
	// One of each of those that stay open, through both replicas.
	ended := make(chan string, 4)
	for name, a := range map[string]*api{"A": h.apiA, "B": h.apiB} {
		p, err := a.openPTY(id, proto.PTYStartRequest{Shell: "echo open; read x"})
		if err != nil {
			t.Fatal(err)
		}
		opened := make(chan bool, 1)
		go func() {
			p.Run(func(b []byte) error {
				select {
				case opened <- true:
				default:
				}
				return nil
			})
			ended <- "terminal on " + name
		}()
		select {
		case <-opened:
		case <-time.After(10 * time.Second):
			t.Fatal("the terminal says nothing")
		}
	}
	tun, err := h.apiB.openTunnel(id, hashServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	go func() { io.ReadAll(tun); ended <- "tunnel" }()
	req, _ := http.NewRequest("GET", h.apiA.base+"/", nil)
	req.Host = strconv.Itoa(port) + "-" + id + ".safepit.safepit-test.local"
	hc := &http.Client{Transport: &http.Transport{}}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%v %v", resp, err)
	}
	defer resp.Body.Close()
	go func() { io.ReadAll(resp.Body); ended <- "preview" }()

	since := time.Now()
	if _, err := owners.SuspendOwner(h.ctx, "o1", "Contact support.", since); err != nil {
		t.Fatal(err)
	}
	for _, a := range []*api{h.apiA, h.apiB} { // at once
		if code := a.do("GET", "/v1/sandboxes/"+id, nil, nil); code != http.StatusForbidden {
			t.Errorf("a key of a suspended owner: %d", code)
		}
	}
	left := map[string]bool{"terminal on A": true, "terminal on B": true, "tunnel": true, "preview": true}
	for late := time.After(8 * time.Second); len(left) > 0; {
		select {
		case what := <-ended:
			t.Logf("%s ended after %s", what, time.Since(since).Round(time.Millisecond))
			delete(left, what)
		case <-late:
			t.Fatalf("still open: %v", left)
		}
	}
	waitFor(t, 8*time.Second, "every sandbox asleep", func() bool {
		l, err := owners.PendingSuspended(h.ctx, "o1", 10)
		return err == nil && len(l) == 0
	})
	// The node itself refuses, whoever asks.
	if _, err := h.node.Resume(h.ctx, id); err == nil {
		t.Error("the node wakes a suspended sandbox")
	}

	if _, err := owners.ResumeOwner(h.ctx, "o1", time.Now()); err != nil {
		t.Fatal(err)
	}
	var sb proto.Sandbox
	if code := h.apiB.do("GET", "/v1/sandboxes/"+id, nil, &sb); code != http.StatusOK || sb.State == proto.StateRunning {
		t.Errorf("back: %d %+v", code, sb)
	}
	if b, err := h.apiB.sandbox(id).ReadFile(h.ctx, "/kept.txt"); err != nil || string(b) != "kept" {
		t.Errorf("its files: %q %v", b, err)
	}
}

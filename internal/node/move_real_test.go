//go:build linux

package node

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// moveForReal moves a sandbox made from req from a to b and back, over the calls
// of the gateway, and checks that nothing in it noticed. The nodes share a store.
func moveForReal(t *testing.T, a, b *Node, req proto.NodeCreateRequest) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") == "injected" {
			io.WriteString(w, "upstream got the key")
		}
	}))
	defer up.Close()
	const id = "moves"
	req.ID, req.Env = id, map[string]string{"MOVE_ENV": "from the bundle"}
	req.Egress = &proto.EgressPolicy{
		AllowDomains: []string{"127.0.0.1"}, InterceptTLS: true, BlockPrivate: new(bool),
		Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "X-Key", Value: "injected", AllowHTTP: true}},
	}
	if _, err := a.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	call := func(n *Node, step string, req, answer any) {
		t.Helper()
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		n.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/internal/v1/sandboxes/"+id+"/move/"+step, bytes.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("%s on %s: %d %s", step, n.ID(), w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), answer); err != nil {
			t.Fatal(err)
		}
	}
	here := func(n *Node) *entry {
		t.Helper()
		e, err := n.acquire(t.Context(), id)
		if err != nil {
			t.Fatalf("on %s: %v", n.ID(), err)
		}
		return e
	}
	e := here(a)
	ca := string(e.proxy.CACertPEM())
	// A file on the root filesystem and one process that keeps its memory.
	r, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Shell: "echo kept > /root/note; sleep 4242 >/dev/null 2>&1 &", Cwd: "/"})
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("%+v %v", r, err)
	}

	move := func(from, to *Node, moveID string, state string) {
		t.Helper()
		var offer proto.MoveOffer
		call(from, "ask", proto.MoveAsk{MoveID: moveID}, &offer)
		if offer.State != state {
			t.Errorf("the offer says it is %s, want %s", offer.State, state)
		}
		call(to, "reserve", proto.MoveReserve{MoveID: moveID, Needs: offer.Needs}, &struct{}{})
		var out proto.MoveBundle
		began := time.Now()
		call(from, "out", proto.MoveOut{MoveID: moveID, To: to.ID(), Key: moveKeyForReal}, &out)
		gone := time.Now()
		call(to, "in", proto.MoveIn{MoveID: moveID, Key: moveKeyForReal, State: out.State, Sealed: out.Sealed}, &struct{}{})
		var s proto.MoveSettled
		call(to, "settle", proto.MoveSettle{MoveID: moveID, Yours: true}, &s)
		t.Logf("%s to %s, %s: out in %v, there after another %v", from.ID(), to.ID(), state, gone.Sub(began).Round(time.Millisecond), time.Since(gone).Round(time.Millisecond))
		want := state
		if state == proto.StatePaused {
			want = proto.StateHibernated
		}
		if s.State != want || s.Error != "" {
			t.Fatalf("settled on %s: %+v, want it %s", to.ID(), s, want)
		}
		s = proto.MoveSettled{}
		call(from, "settle", proto.MoveSettle{MoveID: moveID}, &s)
		if _, still := from.get(id); s.State != "" || still {
			t.Errorf("%s still has it: %+v", from.ID(), s)
		}
	}
	check := func(n *Node) {
		t.Helper()
		e := here(n)
		guestSays(t, e, `cat /root/note; echo "$MOVE_ENV"`, "kept\nfrom the bundle\n")
		// As in resumeHibernated.
		guestSays(t, e, `for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline; echo; done | grep -c "[s]leep 4242"`, "1\n")
		guestSays(t, e, "export http_proxy=http://127.0.0.1:3128; wget -qO- "+up.URL+" 2>/dev/null || curl -s --noproxy '' "+up.URL, "upstream got the key")
		if string(e.proxy.CACertPEM()) != ca {
			t.Errorf("on %s its proxy has another CA", n.ID())
		}
		guestSays(t, e, `cat "$SAFEPIT_CA_CERT"`, ca)
	}
	move(a, b, "mv_1", proto.StateRunning)
	check(b)
	// Back, asleep: B's own hibernation wrote over the snapshot of A.
	if _, err := b.Pause(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	move(b, a, "mv_2", proto.StatePaused)
	if _, err := a.Resume(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	check(a)
	if err := a.Destroy(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	left, err := a.cfg.Snapshots.List(t.Context(), "sandboxes/"+id+"/")
	if err != nil || len(left) != 0 {
		t.Errorf("left in the store: %v %v", left, err)
	}
}

var moveKeyForReal = bytes.Repeat([]byte("k"), 32)

// pairForReal is a node on each of two directories, with one store.
func pairForReal(t *testing.T, open func(dir string) runtime.Runtime) (a, b *Node) {
	t.Helper()
	store, err := snapshot.NewDisk(shortTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	node := func(id string) *Node {
		dir := shortTempDir(t)
		n := realNode(t, dir, open(dir))
		n.cfg.ID, n.cfg.Snapshots, n.forks = id, store, store
		n.cfg.IdleTimeout, n.cfg.HibernateAfter = 0, 0
		t.Cleanup(func() {
			if err := n.Close(); err != nil {
				t.Error(err)
			}
		})
		return n
	}
	return node("n1"), node("n2")
}

func firecrackerForReal(t *testing.T, src string, noJailer bool) func(dir string) runtime.Runtime {
	return func(dir string) runtime.Runtime {
		t.Helper()
		for _, name := range []string{"vmlinux", "templates"} {
			if err := os.Symlink(filepath.Join(src, name), filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		rt, err := runtime.Open("firecracker", dir, runtime.Options{NoJailer: noJailer})
		if err != nil {
			t.Fatal(err)
		}
		return smallDisks{rt.(*runtime.Firecracker)}
	}
}

func gvisorForReal(t *testing.T, templates string) func(dir string) runtime.Runtime {
	return func(dir string) runtime.Runtime {
		t.Helper()
		rt, err := runtime.Open("gvisor", dir, runtime.Options{})
		if err != nil {
			t.Fatal(err)
		}
		rt.(*runtime.GVisor).TemplatesDir = templates
		return rt
	}
}

// TestRealFirecrackerMovesToAnotherNode needs what TestRealFirecrackerLifecycle
// of internal/runtime does.
func TestRealFirecrackerMovesToAnotherNode(t *testing.T) {
	src := os.Getenv("SAFEPIT_TEST_FIRECRACKER_DATA")
	if src == "" {
		t.Skip("SAFEPIT_TEST_FIRECRACKER_DATA is not set")
	}
	for name, noJailer := range map[string]bool{"jailer": false, "plain": true} {
		t.Run(name, func(t *testing.T) {
			if _, err := exec.LookPath("jailer"); !noJailer && (err != nil || os.Geteuid() != 0) {
				t.Skip("needs root and the jailer in PATH")
			}
			a, b := pairForReal(t, firecrackerForReal(t, src, noJailer))
			host, err := a.cfg.Runtime.(runtime.Mover).MoveHost(t.Context(), "", runtime.Spec{})
			if err != nil || host.Version == "" || strings.Count(host.Format, ".") != 2 {
				t.Errorf("the node doesn't know its Firecracker: %+v %v", host, err)
			}
			moveForReal(t, a, b, proto.NodeCreateRequest{MemoryMiB: 128})
		})
	}
}

// TestRealGVisorMovesToAnotherNode needs the template of TestRealGVisorEgress.
func TestRealGVisorMovesToAnotherNode(t *testing.T) {
	templates := os.Getenv("SAFEPIT_TEST_GVISOR_TEMPLATES")
	if templates == "" {
		t.Skip("SAFEPIT_TEST_GVISOR_TEMPLATES is not set")
	}
	a, b := pairForReal(t, gvisorForReal(t, templates))
	moveForReal(t, a, b, proto.NodeCreateRequest{})
}

//go:build linux

package node

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// keptNode is firecrackerNode for a node that adopts the VMs of the one before.
func firecrackerKeptNode(t *testing.T, dir string, readyVMs int) *Node {
	t.Helper()
	rt, err := runtime.Open("firecracker", dir, runtime.Options{KeepRunning: true, ReadyVMs: readyVMs})
	if err != nil {
		t.Fatal(err)
	}
	return realNode(t, dir, smallDisks{rt.(*runtime.Firecracker)})
}

// TestFirecrackerKeptNodeHelper is the first life of the node of
// TestRealFirecrackerRunningSurvivesItsNode: a sandbox running with a process
// in the background, another one paused.
func TestFirecrackerKeptNodeHelper(t *testing.T) {
	dir := os.Getenv(firstNodeDir)
	if dir == "" || os.Getenv("SAFEPIT_TEST_KEPT") == "" {
		t.Skip("helper process of TestRealFirecrackerRunningSurvivesItsNode")
	}
	ready := 0
	if os.Getenv("SAFEPIT_TEST_READY") != "" {
		ready = 4 // half of them are of the default size
	}
	n := firecrackerKeptNode(t, dir, ready)
	var before runtime.ReadyStats
	if ready > 0 {
		// A sandbox of the size has its snapshot made, unless the node is making
		// another one just then. Not many of them: where disks are copied, the
		// node makes VMs ready only after a second without a create.
		var asked time.Time
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
			st, _ := n.ReadyVMs()
			i := slices.IndexFunc(st.Sizes, func(s runtime.ReadySize) bool { return s.MemoryMiB == 128 })
			if i >= 0 && st.Sizes[i].VMs == 2 {
				before = st
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("ready VMs: %+v", st)
			}
			if i >= 0 || st.VMs == 0 || time.Since(asked) < 15*time.Second {
				continue
			}
			asked = time.Now()
			if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "size", MemoryMiB: 128}); err != nil {
				t.Fatal(err)
			}
			if err := n.Destroy(t.Context(), "size"); err != nil {
				t.Fatal(err)
			}
		}
	}
	req := proto.NodeCreateRequest{ID: "kept", MemoryMiB: 128, Env: map[string]string{"RESTART_ENV": "from the record"},
		Egress: &proto.EgressPolicy{
			AllowDomains: []string{"127.0.0.1"}, InterceptTLS: true, BlockPrivate: new(bool),
			Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "X-Key", Value: "injected", AllowHTTP: true}},
		}}
	if _, err := n.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	e, err := n.acquire(t.Context(), "kept")
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Shell: "echo kept > /root/note; sleep 4343 >/dev/null 2>&1 &", Cwd: "/"})
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "paused", MemoryMiB: 128}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Pause(t.Context(), "paused"); err != nil {
		t.Fatal(err)
	}
	if st, _ := n.ReadyVMs(); ready > 0 && (st.Served != before.Served+2 || len(n.List()) != 2) {
		t.Fatalf("ready VMs: %+v; the node lists %+v", st, n.List())
	}
	os.Stdout.WriteString("ready\n")
	io.Copy(io.Discard, os.Stdin) // until the test closes it, or kills us
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestRealFirecrackerRunningSurvivesItsNode: a node that stops or is killed
// leaves its jailed VMs running, and the next one takes them back with their
// processes, files, environment, policy and CA. It needs root, the jailer and
// what TestRealFirecrackerLifecycle of internal/runtime does.
func TestRealFirecrackerRunningSurvivesItsNode(t *testing.T) {
	src := os.Getenv("SAFEPIT_TEST_FIRECRACKER_DATA")
	if src == "" {
		t.Skip("SAFEPIT_TEST_FIRECRACKER_DATA is not set")
	}
	if _, err := exec.LookPath("jailer"); err != nil || os.Geteuid() != 0 {
		t.Skip("needs root and the jailer in PATH")
	}
	// The proxy masks a credential's value in what a server answers, so the
	// server says whether it got it instead of repeating it.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") == "injected" {
			io.WriteString(w, "upstream got the key")
		} else {
			io.WriteString(w, "upstream got no key")
		}
	}))
	defer up.Close()
	for _, name := range []string{"kill -9", "Close", "kill -9, from ready VMs", "Close, from ready VMs"} {
		t.Run(name, func(t *testing.T) {
			how, ready, _ := strings.Cut(name, ", ")
			dir := shortTempDir(t)
			for _, name := range []string{"vmlinux", "templates"} {
				if err := os.Symlink(filepath.Join(src, name), filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			endFirstNode(t, "TestFirecrackerKeptNodeHelper", dir, how, "SAFEPIT_TEST_KEPT=1", "SAFEPIT_TEST_READY="+ready)
			nodeWithoutKey(t, dir)
			n := firecrackerKeptNode(t, dir, 0)
			defer func() {
				for _, id := range []string{"kept", "paused"} {
					n.Destroy(t.Context(), id)
				}
				n.Close()
				if left, _ := filepath.Glob(filepath.Join(dir, "vms", "*", "*", "root")); len(left) > 0 {
					t.Errorf("jails left: %v", left)
				}
			}()
			// The ready VMs that nobody took are gone.
			if jails, _ := filepath.Glob(filepath.Join(dir, "vms", "firecracker", "ready-*", "root")); len(jails) != map[bool]int{true: 2}[ready != ""] {
				t.Errorf("ready VMs after the restart: %v, want only those that are sandboxes", jails)
			}
			if s, err := n.Get("paused"); err != nil || s.State != proto.StatePaused {
				t.Fatalf("the paused sandbox after the restart: %+v %v", s, err)
			}
			if s, err := n.Get("kept"); err != nil || s.State != proto.StateRunning {
				t.Fatalf("the running sandbox after the restart: %+v %v", s, err)
			}
			e, err := n.acquire(t.Context(), "kept")
			if err != nil {
				t.Fatal(err)
			}
			guestSays(t, e, `cat /root/note; echo "$RESTART_ENV"`, "kept\nfrom the record\n")
			guestSays(t, e, `for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline; echo; done | grep -c "[s]leep 4343"`, "1\n")
			guestSays(t, e, "export http_proxy=http://127.0.0.1:3128; wget -qO- "+up.URL+" 2>/dev/null || curl -s --noproxy '' "+up.URL, "upstream got the key")
			guestSays(t, e, "export http_proxy=http://127.0.0.1:3128; { wget -qO- http://example.com 2>&1 || curl -s -o /dev/null -w '%{http_code}' http://example.com; } | grep -c 403", "1\n")
			// The guest read its CA at the start: the proxy has the same one.
			guestSays(t, e, `cat "$SAFEPIT_CA_CERT"`, string(e.proxy.CACertPEM()))
			// Nobody read its console while the node was away; it still runs.
			guestSays(t, e, "echo console > /dev/ttyS0 && echo ok", "ok\n")
			if _, err := n.acquire(t.Context(), "paused"); !errors.Is(err, errPausedByUser) {
				t.Errorf("a call to what a client had paused before the restart: %v", err)
			}
			guestSays(t, resumed(t, n, "paused"), "echo awake", "awake\n")

			// Adopted, they hibernate without a copy, which ends the VMM
			// that this node did not start, and wake with what they had.
			key, err := n.records.key(false)
			if err != nil {
				t.Fatal(err)
			}
			var vmms []int
			for _, id := range []string{"kept", "paused"} {
				r, err := n.records.readRunning(key, id)
				if err != nil {
					t.Fatal(err)
				}
				vmms = append(vmms, r.VM.PID)
			}
			for _, id := range []string{"kept", "paused"} {
				hibernateReal(t, n, id)
			}
			if left, err := n.records.listRunning(); err != nil || len(left) > 0 {
				t.Errorf("running records of hibernated sandboxes: %v %v", left, err)
			}
			for _, pid := range vmms {
				if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err == nil {
					t.Errorf("the adopted VMM %d still runs after its hibernation", pid)
				}
			}
			e = resumed(t, n, "kept")
			guestSays(t, e, `cat /root/note; echo "$RESTART_ENV"`, "kept\nfrom the record\n")
			guestSays(t, e, `for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline; echo; done | grep -c "[s]leep 4343"`, "1\n")
			guestSays(t, e, "export http_proxy=http://127.0.0.1:3128; wget -qO- "+up.URL+" 2>/dev/null || curl -s --noproxy '' "+up.URL, "upstream got the key")
			guestSays(t, resumed(t, n, "paused"), "echo awake", "awake\n")
		})
	}
}

// nodeWithoutKey is a node that can't read the records of the VMs in dir: it
// says so, has no proxy for them, and leaves them to the next one.
func nodeWithoutKey(t *testing.T, dir string) {
	t.Helper()
	key := filepath.Join(dir, "hibernate-key")
	if err := os.Rename(key, key+".away"); err != nil {
		t.Fatal(err)
	}
	n := firecrackerKeptNode(t, dir, 0)
	for _, id := range []string{"kept", "paused"} {
		s, err := n.Get(id)
		if err != nil || s.State != proto.StateError || !strings.Contains(s.StateReason, "key") {
			t.Errorf("%s without the key of its record: %+v %v", id, s, err)
		}
		if _, err := n.acquire(t.Context(), id); err == nil {
			t.Errorf("%s can be used without its record", id)
		}
	}
	n.reap(t.Context())
	if err := n.Close(); err != nil {
		t.Error(err)
	}
	if err := os.Rename(key+".away", key); err != nil {
		t.Fatal(err)
	}
}

// resumed resumes what n.Pause paused.
func resumed(t *testing.T, n *Node, id string) *entry {
	t.Helper()
	if _, err := n.Resume(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	e, err := n.acquire(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// hibernateReal pauses id and runs the reaper until it hibernated: a tick may
// come before the node's HibernateAfter, or while a request is still open.
func hibernateReal(t *testing.T, n *Node, id string) {
	t.Helper()
	if _, err := n.Pause(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		n.reap(t.Context())
		if s, err := n.Get(id); err == nil && s.State == proto.StateHibernated {
			return
		}
		if time.Now().After(deadline) {
			s, err := n.Get(id)
			t.Fatalf("%s was not hibernated: %+v %v", id, s, err)
		}
	}
}

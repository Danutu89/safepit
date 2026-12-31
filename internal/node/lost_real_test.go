//go:build linux

package node

import (
	"bytes"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot/snaptest"
)

// loseForReal puts a sandbox made from req to sleep on a node that is then cut off. It
// wakes on another node, which has only the bucket and the key, with its file and its
// process. Then the first node comes back with all that it had.
func loseForReal(t *testing.T, open func(dir string) runtime.Runtime, req proto.NodeCreateRequest) {
	t.Helper()
	bucket, g := snaptest.New(t), newKeyGateway(t)
	node := func(id string) keptNode {
		dir := shortTempDir(t)
		n := realNode(t, dir, open(dir))
		s3 := bucket.Open(t)
		n.cfg.ID, n.cfg.Snapshots, n.forks, n.cfg.SnapshotsPrivate = id, s3, s3, false
		n.cfg.IdleTimeout, n.cfg.HibernateAfter = 0, time.Hour
		n.keys.link.Store(&JoinConfig{GatewayURL: g.URL})
		t.Cleanup(func() {
			if err := n.Close(); err != nil {
				t.Error(err)
			}
		})
		return keptNode{Node: n, log: &bytes.Buffer{}, disk: hostDisk{state: dir}}
	}
	w := &lostWorld{movePair{node("n1"), node("n2")}, bucket, g}
	g.give("sb1", "n1")
	const secret = "only-the-guest-knows-this"
	req.ID, req.Env = "sb1", map[string]string{"LOST_ENV": secret}
	if _, err := w.a.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	run := func(n keptNode, shell, want string) {
		t.Helper()
		e, err := n.acquire(t.Context(), "sb1")
		if err != nil {
			t.Fatalf("on %s: %v", n.ID(), err)
		}
		guestSays(t, e, shell, want)
	}
	run(w.a, "echo kept > /root/note; sleep 4242 >/dev/null 2>&1 & echo started", "started\n")

	sleep := func(n keptNode) {
		t.Helper()
		if !putToSleep(t, n, "sb1") {
			t.Fatalf("it doesn't sleep on %s", n.ID())
		}
		round(t, n)
		if sb := w.row(t); sb.Sleep == "" {
			t.Fatalf("the row doesn't know how it sleeps: %+v", sb)
		}
	}
	sleep(w.a)
	if held := bucket.Holding(secret); len(held) != 0 {
		t.Errorf("readable in the bucket: %v", held)
	}
	w.cutOff("n1", true)

	if code := w.take(t, w.b, false); code != "" {
		t.Fatal(code)
	}
	check := func() {
		t.Helper()
		began := time.Now()
		w.wake(t, w.b)
		run(w.b, `cat /root/note; echo "$LOST_ENV"`, "kept\n"+secret+"\n")
		t.Logf("it answers on n2 after %v", time.Since(began).Round(time.Millisecond))
		// As in resumeHibernated.
		run(w.b, `for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline; echo; done | grep -c "[s]leep 4242"`, "1\n")
	}
	check()

	// The first node still has it in its memory, and hears that it isn't its own.
	w.cutOff("n1", false)
	if _, err := w.a.Resume(t.Context(), "sb1"); err == nil {
		t.Fatal("it runs on both nodes")
	}
	if held := heldIDs(t, w.a.Node); len(held) != 0 {
		t.Errorf("n1 still has %v", held)
	}
	sleep(w.b)
	check()
	if err := w.b.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	waitKeys(t, bucket, "sandboxes/sb1/", 0)
}

// TestRealFirecrackerLostNode needs what TestRealFirecrackerLifecycle of
// internal/runtime does.
func TestRealFirecrackerLostNode(t *testing.T) {
	src := os.Getenv("SAFEPIT_TEST_FIRECRACKER_DATA")
	if src == "" {
		t.Skip("SAFEPIT_TEST_FIRECRACKER_DATA is not set")
	}
	for name, noJailer := range map[string]bool{"jailer": false, "plain": true} {
		t.Run(name, func(t *testing.T) {
			if _, err := exec.LookPath("jailer"); !noJailer && (err != nil || os.Geteuid() != 0) {
				t.Skip("needs root and the jailer in PATH")
			}
			loseForReal(t, firecrackerForReal(t, src, noJailer), proto.NodeCreateRequest{MemoryMiB: 128})
		})
	}
}

// TestRealGVisorLostNode needs the template of TestRealGVisorEgress.
func TestRealGVisorLostNode(t *testing.T) {
	templates := os.Getenv("SAFEPIT_TEST_GVISOR_TEMPLATES")
	if templates == "" {
		t.Skip("SAFEPIT_TEST_GVISOR_TEMPLATES is not set")
	}
	loseForReal(t, gvisorForReal(t, templates), proto.NodeCreateRequest{})
}

package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// A sandbox that woke before its memory was there has no record that the next
// node would adopt it by, until all of it is.
func TestWokenSandboxIsKeptOnceItsMemoryIsThere(t *testing.T) {
	wake := func(t *testing.T) (*keptMachine, keptNode, string) {
		d, m := newHostDisk(t), newKeptMachine(t)
		n := startKept(t, d, m)
		mustCreate(t, n.Node, "sb1")
		hibernate(t, n.Node, "sb1")
		n.rt.memory = make(chan struct{})
		if _, err := n.Resume(t.Context(), "sb1"); err != nil {
			t.Fatal(err)
		}
		if got := n.rt.restored; len(got) != 1 || !got[0].OwnSnapshot {
			t.Fatalf("restored %+v", got)
		}
		if n.entry(t, "sb1").spec.OwnSnapshot {
			t.Error("the sandbox itself has the mark of its restore")
		}
		rec := filepath.Join(d.state, "running", "sb1.rec")
		if _, err := os.Stat(rec); !os.IsNotExist(err) {
			t.Fatalf("a record of half a memory: %v", err)
		}
		return m, n, rec
	}
	holds := func(t *testing.T, m *keptMachine, d hostDisk, want string) {
		t.Helper()
		next := startKept(t, d, m)
		if got := next.held(); got == nil || strings.Join(*got, ",") != want {
			t.Errorf("the next node holds %v, want %q; log: %s", got, want, next.log)
		}
		if got := strings.Join(m.alive(), ","); got != want {
			t.Errorf("running: %s, want %q", got, want)
		}
	}
	t.Run("killed after", func(t *testing.T) {
		m, n, rec := wake(t)
		close(n.rt.memory)
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			if _, err := os.Stat(rec); err == nil {
				break
			}
			if time.Now().After(end) {
				t.Fatal("no record")
			}
		}
		holds(t, m, n.kill(t), "sb1")
	})
	t.Run("killed before", func(t *testing.T) {
		m, n, _ := wake(t)
		holds(t, m, n.kill(t), "")
	})
	t.Run("stopped before", func(t *testing.T) {
		m, n, _ := wake(t)
		time.AfterFunc(20*time.Millisecond, func() { close(n.rt.memory) })
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		holds(t, m, n.disk, "sb1")
	})
}

// Only a snapshot that nobody else uses may be read while the guest runs.
func TestWhoseSnapshotARestoreReads(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	n := startKept(t, d, m)
	mustCreate(t, n.Node, "src")
	if _, err := n.Fork(t.Context(), "src", "here"); err != nil {
		t.Fatal(err)
	}
	snap, err := n.SnapshotForFork(t.Context(), "src", "there")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.RestoreSnapshot(t.Context(), proto.NodeRestoreRequest{ID: "there", ManifestPrefix: snap.ManifestPrefix}); err != nil {
		t.Fatal(err)
	}
	hibernate(t, n.Node, "src")
	if _, err := n.Fork(t.Context(), "src", "asleep"); err != nil {
		t.Fatal(err)
	}
	// Under the name of another sandbox, whose node may delete it at any time.
	if _, err := snapshot.GetManifest(t.Context(), n.cfg.Snapshots, hibernatePrefix("src")); err != nil {
		t.Fatal(err)
	}
	if _, err := n.RestoreSnapshot(t.Context(), proto.NodeRestoreRequest{ID: "other", ManifestPrefix: hibernatePrefix("src")}); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"here": false, "there": true, "asleep": false, "other": false}
	for _, s := range n.rt.restored {
		if own, ok := want[s.ID]; !ok || own != s.OwnSnapshot {
			t.Errorf("%s: own snapshot %t", s.ID, s.OwnSnapshot)
		}
		delete(want, s.ID)
	}
	if len(want) != 0 {
		t.Errorf("never restored: %v", want)
	}
}

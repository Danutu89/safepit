package gateway

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// noSnapshots checks that no snapshot is on record, and that the node has no
// files of one.
func noSnapshots(t *testing.T, st *badStore, node *snapNode) {
	t.Helper()
	l, err := st.Memory.ListSnapshots(t.Context(), "")
	if n, _ := node.has(); err != nil || len(l) != 0 || n != 0 {
		t.Errorf("left on record: %+v %v, on the node: %d", l, err, n)
	}
}

// A snapshot that the store can't hold is not on the node either, and its name
// is free.
func TestSnapshotNotRecorded(t *testing.T) {
	for _, method := range []string{"CreateSnapshot", "FinishSnapshot"} {
		st := newBadStore()
		s, node := snapServer(t, st)
		id := s.make("a", `{}`)
		path := "/v1/sandboxes/" + id + "/snapshots"
		st.breaks(method, 1)
		s.wantFailure(500, "a", "POST", path, `{"name":"base"}`)
		noSnapshots(t, st, node)
		st.mend()
		if sn := s.save("a", id, "base"); sn.State != proto.SnapshotReady {
			t.Errorf("%s: %+v once the store is back", method, sn)
		}
	}
}

// One short failure of the store doesn't cost the snapshot.
func TestSnapshotRecordedAfterARetry(t *testing.T) {
	st := newBadStore()
	s, node := snapServer(t, st)
	id := s.make("a", `{}`)
	st.on("FinishSnapshot", func(n int) error {
		if n == 1 {
			return errChaos
		}
		return nil
	})
	if sn := s.save("a", id, "base"); sn.State != proto.SnapshotReady {
		t.Errorf("%+v", sn)
	}
	if n, _ := node.has(); n != 1 {
		t.Errorf("%d snapshots on the node", n)
	}
}

// The snapshot is deleted, by its reaper or by somebody else, while the node
// writes it: the client is told, and the files don't stay.
func TestSnapshotDeletedWhileItIsMade(t *testing.T) {
	st := newBadStore()
	s, node := snapServer(t, st)
	id := s.make("a", `{}`)
	st.on("FinishSnapshot", func(int) error {
		l, _ := st.Memory.ListSnapshots(t.Context(), "a")
		for _, sn := range l {
			_ = st.Memory.DeleteSnapshot(t.Context(), sn.ID)
		}
		return nil
	})
	if got := s.want(409, "a", "POST", "/v1/sandboxes/"+id+"/snapshots", `{"name":"base"}`); !strings.Contains(got, "was deleted while it was made") {
		t.Errorf("the client is told %s", got)
	}
	noSnapshots(t, st, node)
}

// A record whose files are gone, but which the store kept, can still be deleted.
func TestSnapshotDeletedAgainAfterAFailure(t *testing.T) {
	st := newBadStore()
	s, node := snapServer(t, st)
	s.save("a", s.make("a", `{}`), "base")
	st.breaks("DeleteSnapshot", 1)
	s.wantFailure(500, "a", "DELETE", "/v1/snapshots/base", "")
	st.mend()
	st.breaks("ListNodes", 1)
	s.wantFailure(503, "a", "DELETE", "/v1/snapshots/base", "")
	st.mend()
	s.want(204, "a", "DELETE", "/v1/snapshots/base", "")
	noSnapshots(t, st, node)
}

// The reaper comes back for the snapshots it could not clear.
func TestAbandonedSnapshotIsRetried(t *testing.T) {
	st := newBadStore()
	s, node := snapServer(t, st)
	for _, id := range []string{"snap1", "snap2"} {
		if err := st.CreateSnapshot(t.Context(), store.Snapshot{ID: id, OwnerID: "a", Name: id, NodeID: "n1", State: proto.SnapshotCreating}, 0); err != nil {
			t.Fatal(err)
		}
		node.snapshots[id] = true
	}
	late := time.Now().Add(createTimeout + createGrace + time.Minute)
	left := func() int {
		l, err := st.Memory.ListSnapshots(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		return len(l)
	}

	st.breaks("ListSnapshots", 1)
	s.reapExpired(late)
	if n := left(); n != 2 {
		t.Fatalf("%d left when they can't be listed", n)
	}
	st.mend()
	// The node fails for one of them only: the other goes.
	node.set(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodDelete || !strings.Contains(r.URL.RawQuery, url.QueryEscape("/snap1")) {
			return false
		}
		writeJSON(w, 500, proto.Error{Error: "busy"})
		return true
	})
	s.reapExpired(late)
	if n := left(); n != 1 {
		t.Fatalf("%d left, want only the one whose files are still there", n)
	}
	node.set(nil)
	s.reapExpired(late)
	noSnapshots(t, st, node)
}

// ---- images ----

const importBody = `{"image":"docker.io/library/alpine:3","name":"alpine"}`

// waitSnapshot waits until the snapshot of owner "a" is no longer being made.
func waitSnapshot(t *testing.T, st *badStore, name string) store.Snapshot {
	t.Helper()
	var sn store.Snapshot
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var err error
		if sn, err = st.Memory.GetSnapshot(t.Context(), "a", name); err != nil {
			t.Fatal(err)
		}
		if sn.State != proto.SnapshotCreating {
			return sn
		}
	}
	t.Fatalf("still being made: %+v", sn)
	return sn
}

// importing answers for a node that knows how to import.
func importing(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasSuffix(r.URL.Path, "/import") {
		return false
	}
	writeJSON(w, http.StatusOK, proto.NodeSnapshot{Runtime: "local", RootOnly: true, VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096, SizeBytes: 1, Digest: "sha256:1"})
	return true
}

// An import that can't start records nothing and asks no node.
func TestImportThatCannotStart(t *testing.T) {
	st := newBadStore()
	s, node := snapServer(t, st)
	node.set(importing)
	for _, method := range []string{"GetTemplate", "ListNodes", "CreateSnapshot"} {
		st.breaks(method, 1)
		s.wantFailure(500, "a", "POST", "/v1/snapshots/import", importBody)
		noSnapshots(t, st, node)
		st.mend()
	}
	for _, body := range []string{
		`{"image":"alpine","name":""}`,
		`{"image":"UPPER CASE","name":"x"}`,
		`{"image":"alpine","name":"x","template":"no-such"}`,
		`{"image":"alpine","name":"x","template":"\u0000"}`,
	} {
		s.want(400, "a", "POST", "/v1/snapshots/import", body)
	}
	putNode(t, st, store.Node{ID: "n1", Capacity: 100, State: "draining"})
	s.want(503, "a", "POST", "/v1/snapshots/import", importBody)
	noSnapshots(t, st, node)
	if node.asked("/import") {
		t.Fatal("the node was asked for an import that was refused")
	}

	putNode(t, st, store.Node{ID: "n1", Capacity: 100})
	s.want(202, "a", "POST", "/v1/snapshots/import", importBody)
	if sn := waitSnapshot(t, st, "alpine"); sn.State != proto.SnapshotReady {
		t.Errorf("%+v", sn)
	}
}

// An import that fails says why on its record, without the addresses of nodes,
// and a new one of that name takes its place.
func TestImportThatFails(t *testing.T) {
	st := newBadStore()
	s, node := snapServer(t, st)
	for _, tc := range []struct {
		name, why string
		answer    func(w http.ResponseWriter, r *http.Request) bool
	}{
		{"refused", "no such image", fail(500, "no such image", "/import")},
		{"older node", "upgrade it", func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/import") {
				http.NotFound(w, r)
				return true
			}
			return false
		}},
		{"lost", "the node could not be reached, or went away", fail(0, "", "/import")},
	} {
		node.set(tc.answer)
		s.want(202, "a", "POST", "/v1/snapshots/import", importBody)
		sn := waitSnapshot(t, st, "alpine")
		if sn.State != proto.SnapshotError || !strings.Contains(sn.Error, tc.why) || strings.Contains(sn.Error, "127.0.0.1") {
			t.Errorf("%s: %s, %q", tc.name, sn.State, sn.Error)
		}
		s.want(409, "a", "POST", "/v1/sandboxes", `{"snapshot":"alpine"}`)
	}
	node.set(importing)
	s.want(202, "a", "POST", "/v1/snapshots/import", importBody)
	if sn := waitSnapshot(t, st, "alpine"); sn.State != proto.SnapshotReady || sn.Error != "" {
		t.Errorf("after the failures: %+v", sn)
	}
	s.want(201, "a", "POST", "/v1/sandboxes", `{"snapshot":"alpine"}`)
}

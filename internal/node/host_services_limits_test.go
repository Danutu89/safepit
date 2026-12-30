package node

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// Many sandboxes of one owner can't take all the connections of a service, and
// all owners together not more than it may have.
func TestHostServiceLimits(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	db := proto.HostSocket{Name: "db", Socket: hostSocket(t, "db"), Owners: []string{"*"}, MaxConnections: 5, MaxConnectionsPerOwner: 3}
	n.setServices(table(1, db), 0)
	at := func(id, owner string) string {
		if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: id, Services: forOwner(owner, dbService)}); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(rt.root(id), "run/db.sock")
	}
	a1, a2, b, c := at("a1", "a"), at("a2", "a"), at("b1", "b"), at("c1", "c")
	first := talk(t, a1, "db")
	talk(t, a1, "db")
	talk(t, a2, "db")
	refusedAt(t, a1, "a fourth connection of the owner")
	refusedAt(t, a2, "a fourth connection of the owner, from another sandbox")
	talk(t, b, "db")
	talk(t, b, "db")
	refusedAt(t, c, "a sixth connection to the service")
	// A connection that ends leaves its place to others.
	first.Close()
	free := func() bool {
		n.services.openMu.Lock()
		defer n.services.openMu.Unlock()
		return n.services.open[serviceUser{service: "db"}] == 4
	}
	for end := time.Now().Add(5 * time.Second); !free(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the place of a closed connection stays taken")
		}
	}
	talk(t, c, "db")
	db.MaxConnections, db.MaxConnectionsPerOwner = 0, 0
	n.setServices(table(2, db), 0)
	talk(t, a1, "db")
}

// The local runtime keeps the listener of its proxy while a sandbox sleeps, so
// nothing but the end of the VM closes the one for services.
func TestHostServicesOnLocalAfterASleep(t *testing.T) {
	dir := t.TempDir()
	rt, err := runtime.NewLocal("")
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := New(Config{ID: "n1", Runtime: rt, Snapshots: snaps, HibernateAfter: time.Nanosecond})
	t.Cleanup(func() { n.Close() })
	n.setServices(table(1, proto.HostSocket{Name: "db", Socket: hostSocket(t, "db"), Owners: []string{"o1"}}), 0)
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", Services: forOwner("o1", dbService)}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rt.BaseDir, "sb1/root/run/db.sock")
	talk(t, path, "db")
	hibernate(t, n, "sb1")
	if e, _ := n.get("sb1"); e.services.Load() != nil {
		t.Error("a sandbox that sleeps has a listener for its services")
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	talk(t, path, "db")
}

// The answer to a register can be older than a change that came meanwhile.
func TestRegisterDoesNotBringAServiceBack(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	old := table(4, proto.HostSocket{Name: "db", Socket: "/run/db.sock", Owners: []string{"*"}})
	n.setServices(old, 0)
	answer, during := old, func() { n.setServices(table(5), 0) }
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		during()
		_ = json.NewEncoder(w).Encode(proto.RegisterNodeResponse{NodeToken: "spn_1", HeartbeatIntervalS: 1, HostServices: answer})
	}))
	defer gw.Close()
	register := func() {
		t.Helper()
		if _, err := n.Register(t.Context(), JoinConfig{GatewayURL: gw.URL, JoinToken: "j"}); err != nil {
			t.Fatal(err)
		}
	}
	register()
	if n.services.rev() != 5 || n.services.socket("o1", "db") != "" {
		t.Error("a service that was taken away is back")
	}
	// A gateway whose store went back is still believed.
	answer, during = table(2), func() {}
	register()
	if n.services.rev() != 2 {
		t.Errorf("the table is number %d", n.services.rev())
	}
}

func TestServiceTrafficIsActivity(t *testing.T) {
	n, rt := newHookNode(t, Config{IdleTimeout: time.Minute})
	n.setServices(table(1, proto.HostSocket{Name: "db", Socket: hostSocket(t, "db"), Owners: []string{"o1"}}), 0)
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", Services: forOwner("o1", dbService)}); err != nil {
		t.Fatal(err)
	}
	c := talk(t, filepath.Join(rt.root("sb1"), "run/db.sock"), "db")
	uncalled(t, n, "sb1", time.Hour)
	say(t, c, "commit", "commit")
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StateRunning)
	// An open connection that says nothing doesn't count.
	e, _ := n.get("sb1")
	e.services.Load().active.Store(time.Now().Add(-time.Hour).UnixNano())
	uncalled(t, n, "sb1", time.Hour)
	e.busyAt.Store(0)
	n.reap(t.Context())
	wantState(t, n, "sb1", proto.StatePaused)
}

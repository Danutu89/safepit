package e2e

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/snapshot/snaptest"
	"github.com/Danutu89/safepit/internal/store"
)

// bucketNode is a node with a directory of its own and a bucket that others have
// too.
type bucketNode struct {
	*node.Node
	rt   movableLocal
	log  *lockedBuffer
	stop context.CancelFunc
	dir  string
}

// addSealed starts the node id. The sandboxes that a client pauses hibernate at
// once. dir is where it keeps its state.
func (env *haEnv) addSealed(id, dir string, b *snaptest.Bucket, capacity int) *bucketNode {
	env.t.Helper()
	rt, err := runtime.NewLocal(filepath.Join(dir, "runtime"))
	if err != nil {
		env.t.Fatal(err)
	}
	log := &lockedBuffer{}
	n := &bucketNode{rt: movableLocal{rt}, log: log, dir: dir}
	n.Node = node.New(node.Config{ID: id, Runtime: n.rt, Snapshots: b.Open(env.t), StateDir: filepath.Join(dir, "state"), Capacity: capacity,
		TokenPath: filepath.Join(dir, "token"), HibernateAfter: time.Millisecond, TickInterval: 10 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	ctx, cancel := context.WithCancel(env.ctx)
	n.stop = cancel
	go n.Run(ctx)
	env.t.Cleanup(func() { cancel(); n.Close() })
	if err := n.Join(ctx, node.JoinConfig{GatewayURL: env.front.URL(), JoinToken: env.a.JoinToken}); err != nil {
		env.t.Fatal(err)
	}
	return n
}

func (env *haEnv) cordon(id string, yes bool) {
	env.t.Helper()
	if err := env.a.Store.SetNodeCordoned(env.t.Context(), id, yes); err != nil {
		env.t.Fatal(err)
	}
}

// asleep pauses a sandbox and waits until it is only in the bucket.
func (env *haEnv) asleep(id string) {
	env.t.Helper()
	env.apiA.want(http.StatusOK, "POST", "/v1/sandboxes/"+id+"/pause", nil, nil)
	waitFor(env.t, 10*time.Second, id+" to hibernate", func() bool { return stateOf(env.t, env.apiA, id) == proto.StateHibernated })
}

// Whatever a node with a bucket writes there is sealed: a sleep, a named snapshot, a
// fork and a move between nodes. Everything goes on as without keys.
func TestSealedSnapshots(t *testing.T) {
	const secret = "what-is-in-the-file"
	env := startHA(t, haOpts{})
	env.cordon("node1", true)
	b := snaptest.New(t)
	n1 := env.addSealed("n1", filepath.Join(env.dir, "n1"), b, 0)
	n2 := env.addSealed("n2", filepath.Join(env.dir, "n2"), b, 0)
	env.cordon("n2", true)
	c := env.apiA
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("n1: %s\nn2: %s", n1.log, n2.log)
		}
	})
	sealedOnly := func(what string) {
		t.Helper()
		if keys := b.Holding(secret); len(keys) != 0 {
			t.Fatalf("%s: plain in %v", what, keys)
		}
	}
	// What is deleted right away was not plain either.
	b.Before(func(method, key string) bool {
		if method == http.MethodDelete && bytes.Contains(b.Get(key), []byte(secret)) {
			t.Errorf("%s was plain", key)
		}
		return true
	})

	var sb, copied, fork proto.Sandbox
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", nil, &sb)
	c.write(sb.ID, "/note", secret)
	env.asleep(sb.ID)
	sealedOnly("a sleep")
	prefix := "sandboxes/" + sb.ID + "/hibernate/"
	if _, err := snapshot.GetManifest(t.Context(), b.Open(t), prefix); !errors.Is(err, snapshot.ErrNeedsKey) {
		t.Fatalf("read with the bucket alone: %v", err)
	}
	c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/resume", nil, nil)
	if got := c.read(sb.ID, "/note"); got != secret {
		t.Fatalf("after a wake: %q", got)
	}

	// A named one, for all nodes.
	var sn proto.Snapshot
	c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/snapshots", proto.SaveSnapshotRequest{Name: "base"}, &sn)
	if !sn.Shared || len(b.Keys("snapshots/"+sn.ID+"/")) == 0 {
		t.Fatalf("%+v; in the bucket: %v", sn, b.Keys(""))
	}
	sealedOnly("a named snapshot")
	env.cordon("n1", true)
	env.cordon("n2", false)
	c.want(http.StatusCreated, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{Snapshot: "base"}, &copied)
	if copied.NodeID != "n2" || c.read(copied.ID, "/note") != secret {
		t.Fatalf("made of it on another node: %+v", copied)
	}
	c.write(copied.ID, "/note", "other")
	c.want(http.StatusOK, "POST", "/v1/sandboxes/"+copied.ID+"/restore", proto.RestoreRequest{Snapshot: "base"}, nil)
	if got := c.read(copied.ID, "/note"); got != secret {
		t.Fatalf("restored in place: %q", got)
	}
	var files []proto.FileEntry
	c.want(http.StatusOK, "GET", "/v1/snapshots/base/files?path=/", nil, &files)
	if len(files) == 0 {
		t.Error("no files listed")
	}

	// n1 takes nothing new: the copies go to n2, through the bucket.
	c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/fork", nil, &fork)
	if fork.NodeID != "n2" || c.read(fork.ID, "/note") != secret {
		t.Fatalf("a fork on another node: %+v", fork)
	}
	waitFor(t, 5*time.Second, "what the fork came by to go", func() bool { return len(b.Keys("sandboxes/"+fork.ID+"/")) == 0 })
	var forks []proto.Sandbox
	c.want(http.StatusCreated, "POST", "/v1/sandboxes/"+sb.ID+"/fork", proto.ForkRequest{Count: 2, Elsewhere: proto.ForkElsewhere}, &forks)
	for _, f := range forks {
		if f.NodeID != "n2" || c.read(f.ID, "/note") != secret {
			t.Fatalf("one of several forks: %+v", f)
		}
	}
	sealedOnly("forks")

	// A move, of one that runs. After it n1 is not even asked.
	if _, err := gateway.AskDrain(t.Context(), env.a.Store, "n1", proto.DrainNodeRequest{TimeoutSec: 60}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, "the sandbox to move", func() bool {
		rs, err := env.a.Store.ListMoves(t.Context(), "n1", sb.ID)
		if err != nil || len(rs) == 1 && rs[0].State == store.MoveFailed {
			t.Fatalf("%+v %v", rs, err)
		}
		return len(rs) == 1 && rs[0].State == store.MoveDone
	})
	sealedOnly("a move")
	if got := c.read(sb.ID, "/note"); got != secret {
		t.Fatalf("after a move: %q", got)
	}
	env.asleep(sb.ID)
	c.want(http.StatusOK, "POST", "/v1/sandboxes/"+sb.ID+"/resume", nil, nil)
	if got := c.read(sb.ID, "/note"); got != secret {
		t.Fatalf("after a wake there: %q\n%s", got, n2.log)
	}
	if strings.Contains(n2.log.String(), secret) {
		t.Error("the log has what is in the file")
	}

	c.want(http.StatusNoContent, "DELETE", "/v1/snapshots/base", nil, nil)
	for _, id := range append([]string{sb.ID, copied.ID, fork.ID}, forks[0].ID, forks[1].ID) {
		c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+id, nil, nil)
	}
	if left := b.Keys(""); len(left) != 0 {
		t.Errorf("left in the bucket: %v", left)
	}
}

// dies ends a node, and returns a copy of what it knew at that moment. The row
// says that nothing was heard of it for a while.
func (env *haEnv) dies(n *bucketNode) (state string) {
	env.t.Helper()
	state = filepath.Join(env.dir, "_"+n.ID()) // short, for the sockets in it
	if err := os.CopyFS(filepath.Join(state, "state"), os.DirFS(filepath.Join(n.dir, "state"))); err != nil {
		env.t.Fatal(err)
	}
	n.stop()
	if err := n.Close(); err != nil {
		env.t.Fatal(err)
	}
	row, err := env.a.Store.GetNode(env.t.Context(), n.ID())
	if err == nil {
		row.LastHeartbeat = time.Now().UTC().Add(-2 * gateway.NodeTTL)
		err = env.a.Store.UpsertNode(env.t.Context(), row)
	}
	if err != nil {
		env.t.Fatal(err)
	}
	return state
}

// loses gives up a node, and returns how it went, by sandbox.
func (env *haEnv) loses(node string, accept bool) map[string]store.MoveRequest {
	env.t.Helper()
	asked, err := gateway.AskLost(env.t.Context(), env.a.Store, node, proto.LoseNodeRequest{AcceptUnreported: accept, TimeoutSec: 60})
	if err != nil {
		env.t.Fatal(err)
	}
	out := map[string]store.MoveRequest{}
	waitFor(env.t, 40*time.Second, "an answer about each sandbox of "+node, func() bool {
		rs, err := env.a.Store.ListMoves(env.t.Context(), node, "")
		if err != nil {
			env.t.Fatal(err)
		}
		for _, r := range rs {
			if r.Lost && r.State != store.MoveWaiting {
				out[r.SandboxID] = r
			}
		}
		return len(out) == len(asked)
	})
	return out
}

// told waits until the row has the sleep of a sandbox.
func (env *haEnv) told(id string) {
	env.t.Helper()
	waitFor(env.t, 10*time.Second, "the row to know how "+id+" sleeps", func() bool {
		sb, err := env.a.Store.GetSandbox(env.t.Context(), id)
		return err == nil && sb.Sleep != ""
	})
}

// A node is gone with its disk. What slept on it wakes on another one, what ran is
// lost, and nothing changes when the node comes back, with or without what it had.
func TestLostNode(t *testing.T) {
	env := startHA(t, haOpts{})
	env.cordon("node1", true)
	b := snaptest.New(t)
	n1 := env.addSealed("n1", filepath.Join(env.dir, "n1"), b, 0)
	c := env.apiA
	var nodes []*bucketNode
	nodes = append(nodes, n1)
	t.Cleanup(func() {
		if t.Failed() {
			for i, n := range nodes {
				t.Logf("node %d, %s: %s", i, n.ID(), n.log)
			}
		}
	})
	asleep := []string{createSandbox(t, c), createSandbox(t, c), createSandbox(t, c)}
	ran := createSandbox(t, c)
	for _, id := range append([]string{ran}, asleep...) {
		c.write(id, "/note", "of "+id)
	}
	for _, id := range asleep {
		env.asleep(id)
		env.told(id)
	}
	n2 := env.addSealed("n2", filepath.Join(env.dir, "n2"), b, 0)
	nodes = append(nodes, n2)

	// It is there: nobody takes anything from it.
	for id, r := range env.loses("n1", true) {
		if r.State != store.MoveFailed || !strings.Contains(r.Note, "sp node drain") {
			t.Fatalf("%s of a node that lives: %+v", id, r)
		}
	}

	had := env.dies(n1)
	if code := c.do("POST", "/v1/sandboxes/"+asleep[0]+"/resume", nil, nil); code/100 != 5 {
		t.Fatalf("a sandbox whose node is gone: %d", code)
	}
	got := env.loses("n1", false)
	for _, id := range asleep {
		if r := got[id]; r.State != store.MoveDone || r.To != "n2" {
			t.Fatalf("one that slept: %+v", r)
		}
	}
	if r := got[ran]; r.State != store.MoveLost {
		t.Fatalf("one that ran: %+v", r)
	}
	if code := c.do("GET", "/v1/sandboxes/"+ran+"/files?path=/note", nil, nil); code != http.StatusGone {
		t.Errorf("one that is lost: %d", code)
	}
	wake := func(id string) {
		t.Helper()
		c.want(http.StatusOK, "POST", "/v1/sandboxes/"+id+"/resume", nil, nil)
		for _, c := range []*api{env.apiA, env.apiB} {
			waitFor(t, 15*time.Second, "both gateways to reach "+id, func() bool {
				return c.do("GET", "/v1/sandboxes/"+id+"/files?path=/note", nil, nil) == http.StatusOK
			})
			if got := c.read(id, "/note"); got != "of "+id {
				t.Fatalf("%s: %q", id, got)
			}
		}
	}
	wake(asleep[0])
	env.asleep(asleep[0])
	env.told(asleep[0])
	wake(asleep[1])

	// It comes back with all that it had, and hears that it is not its own any more.
	n1 = env.addSealed("n1", had, b, 0)
	nodes = append(nodes, n1)
	waitFor(t, 15*time.Second, "the old node to forget", func() bool { return len(n1.List()) == 0 })
	for _, id := range asleep {
		wake(id)
	}
	for _, id := range asleep {
		env.asleep(id)
		env.told(id)
	}

	// Its new node comes back at once, but with nothing. The sandboxes are not lost by
	// that, and a person gives them to another node.
	env.dies(n2)
	n2 = env.addSealed("n2", filepath.Join(env.dir, "x"), b, 0)
	nodes = append(nodes, n2)
	from := time.Now()
	waitFor(t, 30*time.Second, "a heartbeat or two of it", func() bool {
		n, err := env.a.Store.GetNode(t.Context(), "n2")
		return err == nil && n.LastHeartbeat.After(from.Add(500*time.Millisecond))
	})
	for _, id := range asleep {
		if st := stateOf(t, c, id); st != proto.StateHibernated {
			t.Fatalf("%s is %s", id, st)
		}
	}
	for id, r := range env.loses("n2", false) {
		if r.State != store.MoveDone || r.To != "n1" {
			t.Fatalf("%s: %+v", id, r)
		}
		wake(id)
	}
	for _, id := range asleep {
		c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+id, nil, nil)
	}
	// What ran on n1 had nothing in the bucket.
	waitFor(t, 5*time.Second, "the bucket to be empty", func() bool { return len(b.Keys("")) == 0 })
}

// A node is gone for good while the bucket still has the last snapshot of a sandbox
// that ran on it. Once that one is deleted, nobody can read it, and whoever leads the
// gateways has another node delete it. What others have in the bucket stays.
func TestLeftoversOfALostNode(t *testing.T) {
	env := startHA(t, haOpts{})
	env.cordon("node1", true)
	b := snaptest.New(t)
	n1 := env.addSealed("n1", filepath.Join(env.dir, "n1"), b, 0)
	waitFor(t, 5*time.Second, "replica A to lead", func() bool { return env.a.Gateway.IsLeader() })
	c := env.apiA
	ran, sleeps := createSandbox(t, c), createSandbox(t, c)
	c.write(sleeps, "/note", "kept")
	for _, id := range []string{ran, sleeps} {
		env.asleep(id)
		env.told(id)
	}
	c.want(http.StatusOK, "POST", "/v1/sandboxes/"+ran+"/resume", nil, nil)
	n2 := env.addSealed("n2", filepath.Join(env.dir, "n2"), b, 0)
	had := b.Copy()
	env.dies(n1)
	// Here it ended in order, and deleted that. One that dies doesn't.
	for k, data := range had {
		if strings.HasPrefix(k, "sandboxes/"+ran+"/") {
			b.Put(k, data)
		}
	}
	if len(b.Keys("sandboxes/"+ran+"/")) == 0 {
		t.Fatal("a sandbox that runs has nothing in the bucket, so this tests nothing")
	}
	got := env.loses("n1", false)
	if got[ran].State != store.MoveLost || got[sleeps].State != store.MoveDone {
		t.Fatalf("%+v", got)
	}
	gone := createSandbox(t, c)
	c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+gone, nil, nil)
	c.want(http.StatusNoContent, "DELETE", "/v1/sandboxes/"+ran, nil, nil)
	b.Put("sandboxes/"+gone+"/hibernate/manifest.json", []byte("{}")) // deleted only now
	b.Put("sandboxes/unknown/hibernate/manifest.json", []byte("{}"))  // of nobody here
	b.Put("templates/"+ran+"/manifest.json", []byte("{}"))            // no sandbox
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(filepath.Join(env.dir, "safepit.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE sandboxes SET deleted_at = ? WHERE id = ?", time.Now().Add(-7*time.Hour).UnixNano(), ran); err != nil {
		t.Fatal(err)
	}
	was := b.Copy()

	// A looked at the bucket when it began to lead, and does so again in an hour. B
	// leads now, and looks at once.
	env.front.SetTarget(env.b.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := env.a.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, "what is left of the lost sandbox to go", func() bool { return len(b.Keys("sandboxes/"+ran+"/")) == 0 })
	for k := range was {
		if !strings.HasPrefix(k, "sandboxes/"+ran+"/") && b.Get(k) == nil {
			t.Errorf("%s is gone too", k)
		}
	}
	c = env.apiB
	waitFor(t, 15*time.Second, "the other one to wake", func() bool {
		return c.do("POST", "/v1/sandboxes/"+sleeps+"/resume", nil, nil) == http.StatusOK
	})
	if got := c.read(sleeps, "/note"); got != "kept" {
		t.Errorf("%q\n%s", got, n2.log)
	}
}

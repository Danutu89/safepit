package e2e

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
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
	n := &bucketNode{rt: movableLocal{rt}, log: log}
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

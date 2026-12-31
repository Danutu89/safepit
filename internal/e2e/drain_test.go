package e2e

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

// movableLocal is the local runtime, which keeps the files of a sandbox but not
// its processes, as if that were enough to move one.
type movableLocal struct{ *runtime.Local }

func (movableLocal) MoveHost(context.Context, string, runtime.Spec) (runtime.MoveHost, error) {
	return runtime.MoveHost{}, nil
}
func (movableLocal) FitsMove(_, _ runtime.MoveHost) string { return "" }

func (env *haEnv) addMovable(id string) *node.Node {
	env.t.Helper()
	rt, err := runtime.NewLocal(filepath.Join(env.dir, id+"-runtime"))
	if err != nil {
		env.t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(env.dir, "shared-snapshots"))
	if err != nil {
		env.t.Fatal(err)
	}
	n := node.New(node.Config{ID: id, Runtime: movableLocal{rt}, Snapshots: snaps, StateDir: filepath.Join(env.dir, id),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx, cancel := context.WithCancel(env.ctx)
	env.t.Cleanup(func() { cancel(); n.Close() })
	if err := n.Join(ctx, node.JoinConfig{GatewayURL: env.front.URL(), JoinToken: env.a.JoinToken}); err != nil {
		env.t.Fatal(err)
	}
	return n
}

// A node is emptied while clients of both gateways use its sandboxes: no
// request fails, and all are on the other node with what they had.
func TestDrainUnderLoad(t *testing.T) {
	env := startHA(t, haOpts{})
	env.addMovable("m1")
	env.addMovable("m2")
	st := env.a.Store
	cordon := func(id string, yes bool) {
		t.Helper()
		if err := st.SetNodeCordoned(t.Context(), id, yes); err != nil {
			t.Fatal(err)
		}
	}
	cordon("node1", true)
	cordon("m2", true)
	var ids []string
	for i := range 6 {
		id := createSandbox(t, env.apiA)
		ids = append(ids, id)
		if res, err := env.apiA.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: fmt.Sprintf("echo %d > note", i)}); err != nil || res.ExitCode != 0 {
			t.Fatal(res, err)
		}
	}
	waitFor(t, 15*time.Second, "both gateways reach the sandboxes", func() bool {
		_, err := env.apiB.sandbox(ids[0]).Exec(t.Context(), proto.ExecRequest{Cmd: []string{"true"}})
		return err == nil
	})
	for _, id := range ids[4:] {
		if code := env.apiA.do("POST", "/v1/sandboxes/"+id+"/pause", nil, nil); code/100 != 2 {
			t.Fatal(code)
		}
	}
	cordon("m2", false)

	ctx, stop := context.WithCancel(t.Context())
	var calls atomic.Int64
	var wg sync.WaitGroup
	for i, id := range ids[:4] {
		for _, c := range []*api{env.apiA, env.apiB} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ctx.Err() == nil {
					res, err := c.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: "cat note"})
					if err != nil || res.Stdout != fmt.Sprintln(i) {
						t.Errorf("%s: %+v %v", id, res, err)
						return
					}
					calls.Add(1)
					time.Sleep(5 * time.Millisecond)
				}
			}()
		}
	}
	defer wg.Wait()
	defer stop()

	begin := time.Now()
	if _, err := gateway.AskDrain(t.Context(), st, "m1", proto.DrainNodeRequest{TimeoutSec: 60}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 60*time.Second, "all moves have an answer", func() bool {
		rs, err := st.ListMoves(t.Context(), "m1", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rs {
			if r.State == store.MoveFailed {
				t.Fatalf("%+v", r)
			}
			if r.State != store.MoveDone {
				return false
			}
		}
		return len(rs) == len(ids)
	})
	t.Logf("%d sandboxes left in %v, with %d calls until then", len(ids), time.Since(begin).Round(time.Millisecond), calls.Load())
	during := calls.Load()
	waitFor(t, 10*time.Second, "calls after the move", func() bool { return t.Failed() || calls.Load() > during+50 })
	stop()
	wg.Wait()

	if left, err := gateway.OnNode(t.Context(), st, "m1"); err != nil || len(left) != 0 {
		t.Errorf("on m1: %v %v", left, err)
	}
	for i, id := range ids {
		sb, err := st.GetSandbox(t.Context(), id)
		if err != nil || sb.NodeID != "m2" || sb.MoveID != "" {
			t.Errorf("%s: %+v %v", id, sb, err)
		}
		want := proto.StateRunning
		if i >= 4 {
			want = proto.StateHibernated // as after a long pause
		}
		if got := stateOf(t, env.apiB, id); got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
		if i >= 4 {
			if res, err := env.apiB.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: "cat note"}); err == nil {
				t.Errorf("a command woke %s, which a client had paused: %+v", id, res)
			}
			if code := env.apiB.do("POST", "/v1/sandboxes/"+id+"/resume", nil, nil); code/100 != 2 {
				t.Errorf("resume: %d", code)
			}
		}
		if res, err := env.apiB.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: "cat note"}); err != nil || strings.TrimSpace(res.Stdout) != fmt.Sprint(i) {
			t.Errorf("%s: %+v %v", id, res, err)
		}
	}
	if code := env.apiA.do("DELETE", "/v1/sandboxes/"+ids[0], nil, nil); code != http.StatusNoContent && code != http.StatusOK {
		t.Errorf("delete: %d", code)
	}
}

// The gateway that moves the sandboxes stops half way: the other one goes on,
// and every sandbox is whole on one node all along.
func TestDrainGoesOnAtTheNextGateway(t *testing.T) {
	env := startHA(t, haOpts{})
	waitFor(t, 5*time.Second, "replica A to lead", func() bool { return env.a.Gateway.IsLeader() })
	env.addMovable("m1")
	env.addMovable("m2")
	st := env.b.Store
	for id, yes := range map[string]bool{"node1": true, "m2": true} {
		if err := st.SetNodeCordoned(t.Context(), id, yes); err != nil {
			t.Fatal(err)
		}
	}
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = createSandbox(t, env.apiA)
		if res, err := env.apiA.sandbox(ids[i]).Exec(t.Context(), proto.ExecRequest{Shell: fmt.Sprintf("echo %d > note", i)}); err != nil || res.ExitCode != 0 {
			t.Fatal(res, err)
		}
	}
	if err := st.SetNodeCordoned(t.Context(), "m2", false); err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.AskDrain(t.Context(), st, "m1", proto.DrainNodeRequest{TimeoutSec: 120}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, "a move to begin", func() bool {
		moving, err := st.ListMoving(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return len(moving) > 0
	})
	env.front.SetTarget(env.b.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = env.a.Shutdown(ctx) // the moves may outlast it
	cancel()

	var rs []store.MoveRequest
	waitFor(t, 100*time.Second, "the other gateway to end the drain", func() bool {
		var err error
		if rs, err = st.ListMoves(t.Context(), "m1", ""); err != nil {
			t.Fatal(err)
		}
		for _, r := range rs {
			if r.State == store.MoveWaiting {
				return false
			}
		}
		return true
	})
	for _, r := range rs {
		if r.State != store.MoveDone {
			t.Errorf("%+v", r)
		}
	}
	for i, id := range ids {
		if sb, err := st.GetSandbox(t.Context(), id); err != nil || sb.NodeID != "m2" || sb.MoveID != "" {
			t.Errorf("%s: %+v %v", id, sb, err)
		}
		waitFor(t, 10*time.Second, "a command in "+id, func() bool {
			res, err := env.apiB.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: "cat note"})
			return err == nil && res.Stdout == fmt.Sprintln(i)
		})
	}
}

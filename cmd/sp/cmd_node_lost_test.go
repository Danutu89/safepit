package main

import (
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func TestNodeLostCommand(t *testing.T) {
	dir, st := drainStore(t, []string{"asleep", "ran", "newer"}, func(r store.MoveRequest) (string, string) {
		switch {
		case !r.Lost:
			return store.MoveFailed, "it was not asked for because of a lost node"
		case r.SandboxID == "ran":
			return store.MoveLost, "its node was lost while it ran"
		case r.SandboxID == "newer" && !r.Unreported:
			return store.MoveFailed, "it fell asleep later"
		}
		return store.MoveDone, ""
	})
	if _, _, err := st.SetSleep(t.Context(), "a", "asleep", "r1", 1); err != nil {
		t.Fatal(err)
	}
	ask := func(in string, args ...string) (string, string, error) {
		return runCLI(t, in, func() error { return cmdNode(append(append([]string{"lost"}, args...), "--data-dir="+dir)) })
	}
	for _, in := range []string{"", "yes\n", "b\n"} {
		_, errOut, err := ask(in, "a")
		if err == nil || err.Error() != "nothing was done" || !strings.Contains(errOut, "1 sleep in the bucket") || !strings.Contains(errOut, "2 run, or did") {
			t.Fatalf("answered %q: %v\n%s", in, err, errOut)
		}
	}
	if rs, _ := st.ListMoves(t.Context(), "", ""); len(rs) != 0 {
		t.Fatalf("asked for all the same: %+v", rs)
	}
	out, _, err := ask("a\n", "a")
	if err == nil || !strings.Contains(err.Error(), "1 sandboxes stay on node a") {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"asleep moved to b", "ran is lost: its node was lost while it ran", "newer stays: it fell asleep later", "1 sandboxes are on other nodes, 1 are lost"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if out, _, err := ask("", "a", "--yes", "--accept-unreported"); err != nil || !strings.Contains(out, "newer moved to b") {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, _, err := ask("", "none", "--yes"); err == nil || !strings.Contains(err.Error(), "no node") {
		t.Fatalf("no such node: %v", err)
	}
	now := time.Now().UTC()
	if err := st.UpsertNode(t.Context(), store.Node{ID: "own", OwnerID: "o", State: "ready", LastHeartbeat: now, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if out, _, err := ask("", "own"); err != nil || !strings.Contains(out, "nothing is on node own") {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: "theirs", OwnerID: "o", NodeID: "own", State: "running", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ask("", "own", "--yes"); err == nil || !strings.Contains(err.Error(), "belongs to an owner") {
		t.Fatalf("the node of an owner: %v", err)
	}
}

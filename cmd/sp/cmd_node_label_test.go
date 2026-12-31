package main

import (
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestNodeLabelCommand(t *testing.T) {
	dir, st := drainStore(t, nil, nil)
	labels := func(want string) {
		t.Helper()
		if n, err := st.GetNode(t.Context(), "a"); err != nil || n.Labels.String() != want {
			t.Fatalf("%v %v, want %s", n.Labels, err, want)
		}
	}
	if out, _, err := runNode(t, dir, "label", "a", "provider=hetzner", "kind=vm,pool=free"); err != nil || out != "node a: provider=hetzner,kind=vm,pool=free\n" {
		t.Fatal(out, err)
	}
	// What isn't named stays.
	if _, _, err := runNode(t, dir, "label", "a", "kind=metal", "pool="); err != nil {
		t.Fatal(err)
	}
	labels("provider=hetzner,kind=metal")
	for _, args := range [][]string{{}, {"a"}, {"kind=vm"}, {"a", "kind"}, {"a", "kind=big"}, {"a", "size="}, {"a", "zone=", "zone=x"}, {"a", "zone=x", "zone=y"}, {"none", "kind=vm"}} {
		if _, _, err := runNode(t, dir, append([]string{"label"}, args...)...); err == nil {
			t.Errorf("%v was taken", args)
		}
	}
	labels("provider=hetzner,kind=metal")
	if err := st.UpsertNode(t.Context(), store.Node{ID: "own", OwnerID: "o", State: "ready", LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runNode(t, dir, "label", "own", "kind=vm"); err == nil || !strings.Contains(err.Error(), "no labels") {
		t.Errorf("the node of an owner: %v", err)
	}
	if out, _, err := runNode(t, dir, "label", "a", "provider=", "kind="); err != nil || out != "node a has no labels\n" {
		t.Error(out, err)
	}
	labels("")
}

func TestNodeListWarnsOfLoneNodes(t *testing.T) {
	dir, st := drainStore(t, nil, nil) // the node a, of another kind
	put := func(id, cpu string, change func(*store.Node)) {
		t.Helper()
		n := store.Node{ID: id, State: "ready", Runtime: "firecracker", CPUTemplate: cpu, LastHeartbeat: time.Now()}
		if change != nil {
			change(&n)
		}
		if err := st.UpsertNode(t.Context(), n); err != nil {
			t.Fatal(err)
		}
	}
	ls := func(lone ...string) string {
		t.Helper()
		out, errOut, err := runNode(t, dir, "ls")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(errOut, "warning: ") != len(lone) {
			t.Errorf("%s\nwant a warning about %v", errOut, lone)
		}
		for _, id := range lone {
			if !strings.Contains(errOut, " of "+id+": its sandboxes can't move") {
				t.Errorf("nothing about %s in\n%s", id, errOut)
			}
		}
		return out
	}
	ls() // the only node there is
	if err := st.(store.NodeTokenStore).RevokeNodeToken(t.Context(), "a", time.Now()); err != nil {
		t.Fatal(err)
	}
	put("t2-1", "T2", nil)
	put("t2-2", "T2", nil)
	ls()
	put("amd", "T2A", nil)
	if out := ls("amd"); !strings.Contains(out, "T2A") {
		t.Error(out)
	}
	put("gone", "T2A", func(n *store.Node) { n.LastHeartbeat = time.Now().Add(-time.Hour) })
	put("theirs", "T2A", func(n *store.Node) { n.OwnerID = "o" })
	ls("amd")
	// t2-2 takes nothing now, so t2-1 has nobody.
	if err := st.SetNodeCordoned(t.Context(), "t2-2", true); err != nil {
		t.Fatal(err)
	}
	ls("amd", "t2-1")
	put("amd2", "T2A", nil)
	ls("t2-1")
}

func TestNodeDrainByLabel(t *testing.T) {
	dir, st := drainStore(t, []string{"s1", "s2"}, func(r store.MoveRequest) (string, string) {
		if r.Avoid != "provider=x" {
			return store.MoveFailed, "it doesn't say what to avoid"
		}
		if r.Check {
			return store.MoveChecked, ""
		}
		return store.MoveDone, ""
	})
	now := time.Now().UTC()
	for _, id := range []string{"b", "c"} {
		if err := st.UpsertNode(t.Context(), store.Node{ID: id, State: "ready", LastHeartbeat: now, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	for id, provider := range map[string]string{"a": "x", "c": "x", "b": "y"} {
		if err := st.SetNodeLabels(t.Context(), id, proto.NodeLabels{"provider": provider}); err != nil {
			t.Fatal(err)
		}
	}
	cordoned := func(want bool) {
		t.Helper()
		for id, yes := range map[string]bool{"a": want, "c": want, "b": false} {
			if n, err := st.GetNode(t.Context(), id); err != nil || n.Cordoned != yes {
				t.Errorf("%s cordoned: %v %v", id, n.Cordoned, err)
			}
		}
	}
	for _, args := range [][]string{{"a", "--label", "provider=x"}, {"--label", "provider=z"}, {}} {
		if _, _, err := runNode(t, dir, append([]string{"cordon"}, args...)...); err == nil {
			t.Errorf("cordon %v", args)
		}
		if _, _, err := runNode(t, dir, append([]string{"drain"}, args...)...); err == nil {
			t.Errorf("drain %v", args)
		}
	}
	if out, _, err := runNode(t, dir, "drain", "--label", "provider=x", "--check"); err != nil || !strings.Contains(out, "all 2 sandboxes of every node with provider=x could move") {
		t.Fatal(out, err)
	}
	cordoned(false)
	out, _, err := runNode(t, dir, "drain", "--label", "provider=x")
	if err != nil || !strings.Contains(out, "2 nodes with provider=x: a, c") || !strings.Contains(out, "s1 moved to b") || !strings.Contains(out, "sp node uncordon --label provider=x") {
		t.Fatal(out, err)
	}
	cordoned(true)
	if out, _, err := runNode(t, dir, "uncordon", "--label", "provider=x"); err != nil || strings.Count(out, "gets new sandboxes again") != 2 {
		t.Error(out, err)
	}
	cordoned(false)
}

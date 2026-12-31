package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// drainStore is a store with a node "a" that has the sandboxes, and a server
// that answers as answer says.
func drainStore(t *testing.T, ids []string, answer func(r store.MoveRequest) (state, note string)) (dir string, st store.Store) {
	t.Helper()
	dir = t.TempDir()
	st, err := store.Open("sqlite:" + filepath.Join(dir, "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().UTC()
	if err := st.UpsertNode(t.Context(), store.Node{ID: "a", State: "ready", LastHeartbeat: now, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: id, OwnerID: "o", NodeID: "a", State: "running", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	old := []time.Duration{moveLook, moveQuiet, moveGone}
	moveLook = 5 * time.Millisecond
	t.Cleanup(func() { moveLook, moveQuiet, moveGone = old[0], old[1], old[2] })
	if answer == nil {
		return dir, st
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	t.Cleanup(func() { close(done); <-stopped })
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
			}
			rs, _ := st.ListMoves(t.Context(), "", "")
			for _, r := range rs {
				if r.State != store.MoveWaiting {
					continue
				}
				if r.State, r.Note = answer(r); r.State == store.MoveDone {
					r.To = "b"
					if st.BeginMove(t.Context(), r.SandboxID, "m", "a", "b") != nil || st.FinishMove(t.Context(), r.SandboxID, "m") != nil {
						continue
					}
				}
				_ = st.AnswerMove(t.Context(), r)
			}
		}
	}()
	return dir, st
}

func runNode(t *testing.T, dir string, args ...string) (out, errOut string, err error) {
	t.Helper()
	return runCLI(t, "", func() error { return cmdNode(append(args, "--data-dir="+dir)) })
}

func TestNodeDrainCommand(t *testing.T) {
	stay := map[string]bool{"sb2": true}
	dir, st := drainStore(t, []string{"sb1", "sb2", "sb3"}, func(r store.MoveRequest) (string, string) {
		switch {
		case stay[r.SandboxID]:
			return store.MoveFailed, "in use: 1 terminal"
		case r.Check:
			return store.MoveChecked, ""
		}
		return store.MoveDone, ""
	})
	cordoned := func() bool {
		n, err := st.GetNode(t.Context(), "a")
		if err != nil {
			t.Fatal(err)
		}
		return n.Cordoned
	}
	out, _, err := runNode(t, dir, "drain", "a", "--check")
	if err == nil || !strings.Contains(err.Error(), "1 of the 3") || !strings.Contains(out, "sb1 could move") || cordoned() {
		t.Fatalf("%s %v, cordoned %v", out, err, cordoned())
	}
	out, _, err = runNode(t, dir, "drain", "a")
	if err == nil || !strings.Contains(err.Error(), "1 sandboxes stay") || !cordoned() {
		t.Fatalf("%s %v", out, err)
	}
	for _, want := range []string{"sb1 moved to b", "sb2 stays: in use: 1 terminal", "sb3 moved to b"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	delete(stay, "sb2") // the answers of the last run are all given
	if out, _, err = runNode(t, dir, "drain", "a", "--force"); err != nil || !strings.Contains(out, "node a is empty") || !strings.Contains(out, "sp node uncordon a") {
		t.Fatalf("%s %v", out, err)
	}
	if out, _, err = runNode(t, dir, "drain", "a"); err != nil || !strings.Contains(out, "node a is empty") {
		t.Fatalf("%s %v", out, err)
	}
	if _, _, err = runNode(t, dir, "drain", "nope"); err == nil || !strings.Contains(err.Error(), "no node") {
		t.Fatal(err)
	}
}

func TestNodeMoveCommand(t *testing.T) {
	dir, _ := drainStore(t, []string{"sb1"}, func(r store.MoveRequest) (string, string) {
		if r.To == "c" {
			return store.MoveFailed, "no other node c"
		}
		return store.MoveDone, ""
	})
	if out, _, err := runNode(t, dir, "move", "sb1", "--to", "c"); err == nil || !strings.Contains(out, "sb1 stays: no other node c") {
		t.Fatalf("%s %v", out, err)
	}
	if out, _, err := runNode(t, dir, "move", "sb1"); err != nil || !strings.Contains(out, "sb1 moved to b") {
		t.Fatalf("%s %v", out, err)
	}
	if _, _, err := runNode(t, dir, "move", "nope"); err == nil || !strings.Contains(err.Error(), "no sandbox") {
		t.Fatal(err)
	}
	if _, _, err := runNode(t, dir, "move", "sb1", "--timeout", "0s"); err == nil {
		t.Fatal("no time at all was accepted")
	}
}

// Nobody serves the store: the command says so, and ends.
func TestNodeDrainWithoutAServer(t *testing.T) {
	dir, _ := drainStore(t, []string{"sb1"}, nil)
	moveQuiet, moveGone = 20*time.Millisecond, 50*time.Millisecond
	_, errOut, err := runNode(t, dir, "drain", "a", "--timeout", "1s")
	if err == nil || !strings.Contains(err.Error(), "no server took this up") || !strings.Contains(errOut, "no server has taken this up yet") {
		t.Fatalf("%s %v", errOut, err)
	}
}

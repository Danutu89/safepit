package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestGVisorSweepEndsACreateUnderWay: a node that is killed leaves its "runsc
// create" running. The container must not appear after the sweep, or no sandbox
// with that id could be created again.
func TestGVisorSweepEndsACreateUnderWay(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "state")
	started := filepath.Join(base, "started")
	runsc := filepath.Join(base, "runsc")
	script := "#!/bin/sh\ncase \"$*\" in\n" +
		"*create*) : >'" + started + "'; sleep 0.5; : >'" + state + "';;\n" +
		"*delete*) rm -f '" + state + "';;\nesac\n"
	if err := os.WriteFile(runsc, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	g := &GVisor{Runsc: runsc, DataDir: filepath.Join(base, "containers"), noMount: true}
	dir := filepath.Join(g.DataDir, "sbold")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	create := exec.Command(runsc, "create", "sbold")
	create.Dir = dir // as runSandbox has it
	if err := create.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() { create.Wait(); close(gone) }()
	t.Cleanup(func() { create.Process.Kill(); <-gone })
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("create didn't start")
		}
	}

	if err := g.SweepLeftovers(); err != nil {
		t.Fatal(err)
	}
	wantNoEntries(t, g.DataDir)
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("create still runs")
	}
	if _, err := os.Stat(state); err == nil {
		t.Error("the container of the previous node appeared after the sweep")
	}
}

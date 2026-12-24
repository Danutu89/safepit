//go:build linux || darwin

package guest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The number of a group that has emptied must not reach a stranger while the
// agent would still signal it, and must be given back afterwards.
func TestSharedHostKeepsTheGroupNumber(t *testing.T) {
	s, c := newTestGuest(t)
	s.cfg.SharedHost = true
	t.Cleanup(func() { s.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	pidFile := filepath.Join(s.cfg.Root, "child")
	res, err := c.Exec(ctx, proto.ExecRequest{Shell: "sleep 3000 >/dev/null 2>&1 </dev/null & echo $! > " + pidFile})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("exec: %+v %v", res, err)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	groups := s.trackedGroups()
	if len(groups) != 1 {
		t.Fatalf("%d groups tracked, want the one with the child", len(groups))
	}
	g := groups[0]
	if pgid, err := syscall.Getpgid(child); err != nil || pgid != g.pid {
		t.Fatalf("the child is in group %d (%v), not in %d", pgid, err, g.pid)
	}

	if err := syscall.Kill(child, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the child to go", func() bool { return g.onlyHolderLeft(listProcs()) })
	if !groupAlive(g.pid) {
		t.Error("the number is free while the agent still knows the group")
	}

	// The next command that ends drops it.
	if _, err := c.Exec(ctx, proto.ExecRequest{Shell: "true"}); err != nil {
		t.Fatal(err)
	}
	if n := len(s.trackedGroups()); n != 0 {
		t.Errorf("%d groups still tracked", n)
	}
	if !g.gone {
		t.Error("the empty group is still considered ours")
	}
	// The killed child is in it until its new parent has reaped it.
	waitFor(t, "the number to be free", func() bool { return !groupAlive(g.pid) })
}

func TestSharedHostRefusesCommandsAfterClose(t *testing.T) {
	s, c := newTestGuest(t)
	s.cfg.SharedHost = true
	s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	for _, background := range []bool{false, true} {
		res, err := c.Exec(ctx, proto.ExecRequest{Shell: "sleep 3000", Background: background})
		if err != nil {
			t.Fatal(err)
		}
		if res.Error == "" || res.TimedOut {
			t.Errorf("background %v: %+v", background, res)
		}
	}
	if n := len(s.trackedGroups()); n != 0 {
		t.Errorf("%d groups tracked", n)
	}
}

// After Close the owner deletes the root, so a command that was just starting
// must not write in it any more.
func TestSharedHostCloseWaitsForStartingCommands(t *testing.T) {
	for i := range 100 {
		root := filepath.Join(t.TempDir(), "root")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		s, err := New(Config{Root: root, StateDir: t.TempDir(), SharedHost: true})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for j := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := exec.Command("/bin/sh", "-c", "echo x > "+strconv.Itoa(j))
				c.Dir = root
				configureProc(c, false)
				_ = s.run(context.Background(), c)
			}()
		}
		time.Sleep(time.Duration(i%20) * 100 * time.Microsecond)
		s.Close()
		before, _ := os.ReadDir(root)
		wg.Wait()
		if after, _ := os.ReadDir(root); len(after) != len(before) {
			t.Fatalf("round %d: %d files when Close returned, %d later", i, len(before), len(after))
		}
	}
}

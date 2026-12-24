//go:build linux

package runtime

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

// waitCount waits until exactly want processes of the sandbox have the command
// line cmd. A regular expression in brackets keeps the shell that asks out.
func waitCount(t *testing.T, c *guest.Client, cmd string, want int) {
	t.Helper()
	pattern := fmt.Sprintf("[%c]%s", cmd[0], cmd[1:])
	got := ""
	for range 60 {
		got = strings.TrimSpace(realShell(t, c, "ps -eo args | grep -c '^"+pattern+"$'").Stdout)
		if got == strconv.Itoa(want) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: %s processes, want %d\n%s", cmd, got, want, realShell(t, c, "ps -eo pid,ppid,pgid,sid,user,args").Stdout)
}

// TestRealGVisorKillsOtherUsers: root in the sandbox starts a command as
// another user; the timeout, the caller going away and a kill still end it.
func TestRealGVisorKillsOtherUsers(t *testing.T) {
	g := realGVisor(t)
	if _, err := g.Create(t.Context(), Spec{ID: "gvkill", MemoryMiB: 256, DiskMiB: 100}); err != nil {
		t.Fatal(err)
	}
	c := realGuest(t, g, "gvkill")
	const su = "su -s /bin/sh www-data -c "

	t.Run("timeout", func(t *testing.T) {
		start := time.Now()
		r, err := c.Exec(t.Context(), proto.ExecRequest{Shell: su + "'sleep 77'", Cwd: "/", TimeoutMs: 700})
		if err != nil || !r.TimedOut {
			t.Fatalf("%+v, %v; want a timeout", r, err)
		}
		waitCount(t, c, "sleep 77", 0)
		if d := time.Since(start); d > 8*time.Second {
			t.Errorf("took %v", d)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := c.ExecStream(ctx, proto.ExecRequest{Shell: su + "'sleep 78'", Cwd: "/"}, nil)
			done <- err
		}()
		waitCount(t, c, "sleep 78", 1)
		cancel()
		if err := <-done; err == nil {
			t.Error("the cancelled exec returned no error")
		}
		waitCount(t, c, "sleep 78", 0)
	})
	t.Run("background", func(t *testing.T) {
		r, err := c.Exec(t.Context(), proto.ExecRequest{Shell: su + "'sleep 79 & sleep 80'", Cwd: "/", Background: true})
		if err != nil || r.PID == 0 {
			t.Fatalf("%+v, %v", r, err)
		}
		waitCount(t, c, "sleep 79", 1)
		waitCount(t, c, "sleep 80", 1)
		if err := c.Kill(t.Context(), r.PID); err != nil {
			t.Fatal(err)
		}
		waitCount(t, c, "sleep 79", 0)
		waitCount(t, c, "sleep 80", 0)
	})
}

// TestRealGVisorSignalsStayInside: with every process of the sandbox signalled
// by its root, neither another sandbox nor the host loses one.
func TestRealGVisorSignalsStayInside(t *testing.T) {
	g := realGVisor(t)
	for _, id := range []string{"gvsig1", "gvsig2"} {
		if _, err := g.Create(t.Context(), Spec{ID: id, MemoryMiB: 256, DiskMiB: 100}); err != nil {
			t.Fatal(err)
		}
	}
	a, b := realGuest(t, g, "gvsig1"), realGuest(t, g, "gvsig2")
	host := exec.Command("sleep", "4711")
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() { host.Wait(); close(gone) }()
	t.Cleanup(func() { host.Process.Kill(); <-gone })

	bg, err := b.Exec(t.Context(), proto.ExecRequest{Shell: "sleep 4712", Cwd: "/", Background: true})
	if err != nil {
		t.Fatal(err)
	}
	// The host's pids and the other sandbox's don't exist here.
	r := realShell(t, a, fmt.Sprintf("ps -eo args; echo --; kill -9 %d; echo $?", host.Process.Pid))
	if seen, code, _ := strings.Cut(r.Stdout, "--\n"); strings.Contains(seen, "sleep 47") || code != "1\n" {
		t.Errorf("the sandbox sees or signals a process of the host: %+v", r)
	}
	// Every number there can be, then everything at once.
	r = realShell(t, a, fmt.Sprintf(`for p in $(seq 2 40000); do [ $p = $$ ] || kill -0 $p 2>/dev/null && echo $p; done | wc -l; kill -9 %d %d 2>/dev/null; true`, host.Process.Pid, host.Process.Pid+1))
	if r.ExitCode != 0 {
		t.Fatalf("%+v", r)
	}
	a.Exec(t.Context(), proto.ExecRequest{Shell: "kill -9 -1", Cwd: "/", TimeoutMs: 3000})
	select {
	case <-gone:
		t.Fatal("a sandbox killed a process of the host")
	case <-time.After(300 * time.Millisecond):
	}
	procs, err := b.Procs(t.Context())
	if err != nil || len(procs) != 1 || procs[0].PID != bg.PID || !procs[0].Running {
		t.Fatalf("the other sandbox: %+v, %v", procs, err)
	}
}

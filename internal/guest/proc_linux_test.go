package guest

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// alive returns how many processes run exactly this command line.
func alive(cmd string) int {
	n := 0
	for _, p := range listProcs() {
		b, _ := os.ReadFile("/proc/" + strconv.Itoa(p.pid) + "/cmdline")
		if strings.TrimSuffix(strings.ReplaceAll(string(b), "\x00", " "), " ") == cmd {
			n++
		}
	}
	return n
}

func waitAlive(t *testing.T, cmd string, want int) {
	t.Helper()
	for range 100 {
		if alive(cmd) == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%q: %d processes, want %d", cmd, alive(cmd), want)
}

// The look after every command must show what the full list shows, the exited
// and not yet reaped holder included.
func TestListGroupsIsListProcsOfThoseGroups(t *testing.T) {
	c := exec.Command("sh", "-c", "sleep 3000 & wait")
	configureProc(c, false)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	g := &cmdGroup{pid: c.Process.Pid, running: true}
	t.Cleanup(func() { g.kill(); _ = c.Wait() })
	h, err := holdGroup(g.pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Wait() })
	members := func(procs []procStat) (pids []int, holder byte) {
		for _, p := range procs {
			if p.pgrp == g.pid {
				pids = append(pids, p.pid)
			}
			if p.pid == h.Process.Pid {
				holder = p.state
			}
		}
		return pids, holder
	}
	for range 200 {
		if pids, holder := members(listProcs()); len(pids) == 3 && holder == 'Z' {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	all, _ := members(listProcs())
	got := listGroups(map[int]bool{g.pid: true})
	pids, holder := members(got)
	if len(all) != 3 || !slices.Equal(pids, all) || len(got) != len(all) || holder != 'Z' {
		t.Errorf("listGroups: %+v (holder %q), listProcs: %v", got, holder, all)
	}
}

// It runs after every command, whatever else runs on the machine.
func TestListGroupsCostsNothingPerProcess(t *testing.T) {
	none := map[int]bool{-1: true}
	if n := testing.AllocsPerRun(20, func() { listGroups(none) }); n > 5 {
		t.Errorf("%v allocations with %d processes", n, len(listProcs()))
	}
}

// TestKillReachesOtherSessions: su, sudo and script start their command in a
// session of its own, outside the process group of the exec.
func TestKillReachesOtherSessions(t *testing.T) {
	_, c := newTestGuest(t)
	bystander, err := c.Exec(t.Context(), proto.ExecRequest{Cmd: []string{"setsid", "-w", "sleep", "870"}, Background: true})
	if err != nil {
		t.Fatal(err)
	}
	waitAlive(t, "sleep 870", 1)

	t.Run("timeout", func(t *testing.T) {
		r, err := c.Exec(t.Context(), proto.ExecRequest{
			Shell: "setsid -w sh -c '(sleep 871 &); setsid -w sleep 871; true'; true", TimeoutMs: 500})
		if err != nil || !r.TimedOut {
			t.Fatalf("%+v, %v", r, err)
		}
		waitAlive(t, "sleep 871", 0)
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.ExecStream(ctx, proto.ExecRequest{Shell: "setsid -w sleep 872; true"}, nil)
		}()
		waitAlive(t, "sleep 872", 1)
		cancel()
		<-done
		waitAlive(t, "sleep 872", 0)
	})
	t.Run("background", func(t *testing.T) {
		r, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "(setsid -w sleep 873; true) & exit 0", Background: true})
		if err != nil {
			t.Fatal(err)
		}
		waitAlive(t, "sleep 873", 1)
		if err := c.Kill(t.Context(), r.PID); err != nil {
			t.Fatal(err)
		}
		waitAlive(t, "sleep 873", 0)
	})
	t.Run("daemon of a command that ended", func(t *testing.T) {
		r, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "setsid sleep 874 >/dev/null 2>&1 </dev/null &"})
		if err != nil || r.ExitCode != 0 {
			t.Fatalf("%+v, %v", r, err)
		}
		waitAlive(t, "sleep 874", 1)
		for _, p := range listProcs() {
			b, _ := os.ReadFile("/proc/" + strconv.Itoa(p.pid) + "/cmdline")
			if string(b) == "sleep\x00874\x00" {
				killGroup(p.pgrp)
			}
		}
	})

	if alive("sleep 870") != 1 {
		t.Error("another command was killed too")
	}
	if err := c.Kill(t.Context(), bystander.PID); err != nil {
		t.Fatal(err)
	}
	waitAlive(t, "sleep 870", 0)
}

// TestKillWhileTheHolderStarts: a child of Go blocks the thread that forked it
// until its exec. If the kill of the group stops the holder in between, and the
// garbage collector then waits for that thread, the whole agent stays blocked,
// timers included, so another process has to watch it.
func TestKillWhileTheHolderStarts(t *testing.T) {
	const child = "SAFEPIT_TEST_HOLDER"
	if os.Getenv(child) == "" {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKillWhileTheHolderStarts$")
		c.Env = append(os.Environ(), child+"=1")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v (%v)\n%s", err, ctx.Err(), out)
		}
		return
	}
	go func() {
		for t.Context().Err() == nil {
			runtime.GC()
		}
	}()
	took := time.Millisecond // the last start of a holder
	for i := range 1000 {
		leader := exec.Command("/bin/sleep", "3000")
		configureProc(leader, false)
		if err := leader.Start(); err != nil {
			t.Fatal(err)
		}
		killed, begin, wait := make(chan struct{}), time.Now(), took*time.Duration(i%20)/20
		go func() {
			defer close(killed)
			for time.Since(begin) < wait {
			}
			killTree(leader.Process.Pid)
		}()
		// An error means that the kill came first.
		if holder, err := holdGroup(leader.Process.Pid); err == nil {
			took = time.Since(begin)
			_ = holder.Wait()
		}
		<-killed
		_ = leader.Wait()
	}
}

func TestParseStat(t *testing.T) {
	for in, want := range map[string]procStat{
		"12 (sh) S 1 12 11 0 -1":        {pid: 12, ppid: 1, pgrp: 12, session: 11, state: 'S'},
		"12 (a) S 9 9 9 (b)) R 1 2 3 0": {pid: 12, ppid: 1, pgrp: 2, session: 3, state: 'R'},
		"12 () x) S 1 0 0":              {pid: 12, ppid: 1, state: 'S'},
	} {
		if got, ok := parseStat([]byte(in)); !ok || got != want {
			t.Errorf("%q: %+v, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "12", "12 (sh", "12 (sh) S 1 2", ")(", "x (sh) S 1 2 3", "12 (sh) S -1 2 3", "12 (sh) S 1 2 99999999999999999999"} {
		if got, ok := parseStat([]byte(in)); ok {
			t.Errorf("%q: %+v", in, got)
		}
	}
}

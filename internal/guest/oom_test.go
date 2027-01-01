//go:build linux || darwin

package guest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// A shell that counts a kill, as the kernel does before it sends the signal,
// and then dies of the same signal.
func TestExecOOMKilled(t *testing.T) {
	s, c := newTestGuest(t)
	counter := filepath.Join(t.TempDir(), "vmstat")
	s.oomCounters = []string{filepath.Join(t.TempDir(), "absent"), counter}
	count := `printf 'nr_free 5\noom_kill 3\noom_kill_x 9\n' > ` + counter
	for _, tt := range []struct {
		name, shell string
		timeoutMs   int
		want        bool
		kills       int
		code        int
	}{
		{"killed", count + `; kill -9 $$`, 0, true, 1, -1},
		{"a child of the shell", count + `; sh -c 'kill -9 $$'; exit $?`, 0, true, 1, 137},
		{"SIGKILL without a kill for memory", `kill -9 $$`, 0, false, 0, -1},
		{"a compiler of make, or another process, was the victim", count + `; exit 1`, 0, false, 1, 1},
		{"another signal", count + `; kill -15 $$`, 0, false, 1, -1},
		{"timed out meanwhile", count + `; exec sleep 100`, 300, false, 1, -1},
		{"it went on", count, 0, false, 1, 0},
		{"fine", "true", 0, false, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reset := func() {
				if err := os.WriteFile(counter, []byte("nr_free 5\noom_kill 2\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			req := proto.ExecRequest{Shell: tt.shell, TimeoutMs: tt.timeoutMs}
			reset()
			res, err := c.Exec(t.Context(), req)
			if err != nil || res.OOMKilled != tt.want || res.OOMKills != tt.kills || res.ExitCode != tt.code {
				t.Errorf("JSON: %+v, %v; want oom_killed %v, oom_kills %d and exit code %d", res, err, tt.want, tt.kills, tt.code)
			}
			reset()
			var last proto.ExecEvent
			if _, err := c.ExecStream(t.Context(), req, func(ev proto.ExecEvent) { last = ev }); err != nil {
				t.Fatal(err)
			}
			if want := (proto.ExecEvent{Type: "exit", ExitCode: tt.code, OOMKilled: tt.want, OOMKills: tt.kills}); last != want {
				t.Errorf("SSE ends with %+v, want %+v", last, want)
			}
		})
	}
}

func TestBackgroundOOMKilled(t *testing.T) {
	s, c := newTestGuest(t)
	counter := filepath.Join(t.TempDir(), "vmstat")
	s.oomCounters = []string{counter}
	if err := os.WriteFile(counter, []byte("oom_kill 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(shell string) *bgProc {
		t.Helper()
		res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: shell, Background: true})
		if err != nil || res.PID == 0 {
			t.Fatalf("%+v, %v", res, err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.procs[res.PID]
	}
	ended := func(p *bgProc) proto.Process {
		t.Helper()
		waitFor(t, "the process ends", func() bool { return !p.snapshot().Running })
		return p.snapshot()
	}
	if p := ended(run(`echo 'oom_kill 1' > ` + counter + `; kill -9 $$`)); !p.OOMKilled || p.OOMKills != 1 {
		t.Errorf("%+v, want oom_killed", p)
	}
	// Stopped by its user, while the kernel killed something else.
	p := run(`echo 'oom_kill 2' > ` + counter + `; echo > ` + counter + `.done; exec sleep 100`)
	waitFor(t, "the counter moves", exists(counter+".done"))
	if s := p.snapshot(); s.OOMKills != 1 || s.OOMKilled {
		t.Errorf("while it runs: %+v, want 1 kill, of another process", s)
	}
	if err := c.Kill(t.Context(), p.snapshot().PID); err != nil {
		t.Fatal(err)
	}
	if p := ended(p); p.OOMKilled {
		t.Errorf("%+v, want no oom_killed after a kill", p)
	}
}

// Nothing counts on macOS and on gVisor.
func TestOOMNoCounter(t *testing.T) {
	s, c := newTestGuest(t)
	s.oomCounters = []string{filepath.Join(t.TempDir(), "absent")}
	if res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: `kill -9 $$`}); err != nil || res.OOMKilled || res.OOMKills != 0 || res.ExitCode != -1 {
		t.Errorf("%+v, %v", res, err)
	}
}

// TestRealOOM lets the kernel kill a command. It takes all the memory there is,
// so only in a container or a VM with a small limit:
//
//	CGO_ENABLED=0 go test -c -o guest.test ./internal/guest
//	docker run --rm --memory 64m --memory-swap 64m -e SAFEPIT_TEST_REAL_OOM=1 \
//	    -v "$PWD/guest.test:/guest.test:ro" busybox /guest.test -test.run RealOOM -test.v
func TestRealOOM(t *testing.T) {
	if os.Getenv("SAFEPIT_TEST_REAL_OOM") == "" {
		t.Skip("set SAFEPIT_TEST_REAL_OOM in a container with little memory")
	}
	_, c := newTestGuest(t)
	for _, shell := range []string{`exec tail /dev/zero`, `tail /dev/zero; exit $?`} {
		start := time.Now()
		res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: shell})
		if err != nil || !res.OOMKilled {
			t.Errorf("%s: %+v, %v; want oom_killed", shell, res, err)
		}
		t.Logf("%s: exit code %d, %q after %s", shell, res.ExitCode, strings.TrimSpace(res.Error), time.Since(start).Round(time.Millisecond))
	}
	if res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: `kill -9 $$`}); err != nil || res.OOMKilled {
		t.Errorf("after a kill that isn't for memory: %+v, %v", res, err)
	}
}

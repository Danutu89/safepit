package runtime

import (
	"context"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// eachLocal runs f with the agent in this process, as `sp --runtime=local`
// has it, and with the real guest-agent as a process of its own.
func eachLocal(t *testing.T, f func(t *testing.T, l *Local)) {
	agent := filepath.Join(t.TempDir(), "guest-agent")
	if out, err := exec.Command("go", "build", "-o", agent, "../../cmd/guest-agent").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for name, bin := range map[string]string{"in process": "", "subprocess": agent} {
		t.Run(name, func(t *testing.T) {
			l, err := NewLocal("")
			if err != nil {
				t.Fatal(err)
			}
			l.AgentBinary = bin
			t.Cleanup(func() { l.Close() })
			f(t, l)
		})
	}
}

const startSleep = "sleep 3000 >/dev/null 2>&1 </dev/null & echo $! >pid"

// leave creates a sandbox, runs start in it and returns the process whose
// number that leaves in the file pid.
func leave(t *testing.T, l *Local, id string, start func(ctx context.Context, id string) error) int {
	t.Helper()
	if _, err := l.Create(t.Context(), Spec{ID: id}); err != nil {
		t.Fatal(err)
	}
	if err := start(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	var pid int
	for deadline := time.Now().Add(20 * time.Second); pid == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, _ := client(l, id).ReadFile(t.Context(), "/pid")
		if s, ok := strings.CutSuffix(string(b), "\n"); ok {
			pid, _ = strconv.Atoi(s)
		}
	}
	if pid == 0 {
		t.Fatal("the command didn't start")
	}
	t.Cleanup(func() {
		if t.Failed() {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return pid
}

func running(pid int) bool { return syscall.Kill(pid, 0) == nil }

func wantGone(t *testing.T, pid int) {
	t.Helper()
	// Killed, it is still there until its new parent has reaped it.
	for deadline := time.Now().Add(20 * time.Second); running(pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d outlived its sandbox", pid)
		}
	}
}

// TestLocalDestroyEndsWhatCommandsLeft: nothing else on this machine ends what
// a command left behind, there is no VM or container to go away with it.
func TestLocalDestroyEndsWhatCommandsLeft(t *testing.T) {
	eachLocal(t, func(t *testing.T, l *Local) {
		run := func(req proto.ExecRequest) func(context.Context, string) error {
			return func(ctx context.Context, id string) error {
				_, err := client(l, id).Exec(ctx, req)
				return err
			}
		}
		starts := map[string]func(context.Context, string) error{
			"ampersand":              run(proto.ExecRequest{Shell: startSleep}),
			"background":             run(proto.ExecRequest{Shell: startSleep + "; wait", Background: true}),
			"background and exited":  run(proto.ExecRequest{Shell: startSleep, Background: true}),
			"ampersand, output kept": run(proto.ExecRequest{Shell: "sleep 3000 & echo $! >pid"}),
			"stream": func(ctx context.Context, id string) error {
				_, err := client(l, id).ExecStream(ctx, proto.ExecRequest{Shell: startSleep}, nil)
				return err
			},
			"still in the foreground": func(ctx context.Context, id string) error {
				go client(l, id).Exec(ctx, proto.ExecRequest{Shell: startSleep + "; wait"})
				return nil
			},
		}
		n := 0
		for name, start := range starts {
			for _, state := range []string{"running", "paused", "agent stopped"} {
				if state == "agent stopped" && l.AgentBinary == "" {
					continue
				}
				n++
				id := "sbleft" + strconv.Itoa(n)
				t.Run(name+", "+state, func(t *testing.T) {
					pid := leave(t, l, id, start)
					switch state {
					case "paused":
						if err := l.Pause(t.Context(), id); err != nil {
							t.Fatal(err)
						}
					case "agent stopped": // it answers nothing, and nobody knows
						in, _ := l.get(id)
						in.proc.Process.Signal(syscall.SIGSTOP)
					}
					if !running(pid) {
						t.Fatal("it must run for as long as the sandbox does")
					}
					if err := l.Destroy(t.Context(), id); err != nil {
						t.Fatal(err)
					}
					wantGone(t, pid)
				})
			}
		}
	})
}

func TestLocalCloseEndsWhatCommandsLeft(t *testing.T) {
	eachLocal(t, func(t *testing.T, l *Local) {
		start := func(ctx context.Context, id string) error {
			_, err := client(l, id).Exec(ctx, proto.ExecRequest{Shell: startSleep})
			return err
		}
		a, b := leave(t, l, "sbclosea", start), leave(t, l, "sbcloseb", start)
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		wantGone(t, a)
		wantGone(t, b)
	})
}

// TestLocalDestroySparesOthers: another sandbox and a process of the machine.
func TestLocalDestroySparesOthers(t *testing.T) {
	eachLocal(t, func(t *testing.T, l *Local) {
		stranger := exec.Command("sleep", "3000")
		stranger.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := stranger.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan struct{})
		go func() { stranger.Wait(); close(exited) }()
		t.Cleanup(func() { stranger.Process.Kill(); <-exited })

		start := func(ctx context.Context, id string) error {
			_, err := client(l, id).Exec(ctx, proto.ExecRequest{Shell: startSleep})
			return err
		}
		gone, kept := leave(t, l, "sbsparea", start), leave(t, l, "sbspareb", start)
		if err := l.Destroy(t.Context(), "sbsparea"); err != nil {
			t.Fatal(err)
		}
		wantGone(t, gone)
		if !running(kept) {
			t.Error("a process of another sandbox was killed")
		}
		select {
		case <-exited:
			t.Error("a process outside the sandboxes was killed")
		default:
		}
		// The agent of the other sandbox still answers and starts commands.
		if res, err := client(l, "sbspareb").Exec(t.Context(), proto.ExecRequest{Shell: "echo ok"}); err != nil || res.Stdout != "ok\n" {
			t.Errorf("%+v, %v", res, err)
		}
	})
}

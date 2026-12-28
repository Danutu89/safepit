package runtime

import (
	"os"
	"os/exec"
	goruntime "runtime"
	"strconv"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
)

// TestPinnedChild is not a test: TestPinProcess runs it as a process with threads.
func TestPinnedChild(t *testing.T) {
	if os.Getenv("PINNED_CHILD") == "" {
		t.Skip("only for TestPinProcess")
	}
	ready := make(chan struct{})
	for range 3 {
		go func() {
			goruntime.LockOSThread()
			ready <- struct{}{}
			select {}
		}()
		<-ready
	}
	_, _ = os.Stdout.WriteString("ready\n")
	_, _ = os.Stdin.Read(make([]byte, 1))
}

// All threads of a process get one CPU, the same, and the next process another.
func TestPinProcess(t *testing.T) {
	var all unix.CPUSet
	if err := unix.SchedGetaffinity(0, &all); err != nil {
		t.Fatal(err)
	}
	if all.Count() < 2 {
		t.Skip("needs 2 CPUs")
	}
	start := func() int {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPinnedChild$")
		cmd.Env = append(os.Environ(), "PINNED_CHILD=1")
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { in.Close(); _ = cmd.Wait() })
		if _, err := out.Read(make([]byte, 6)); err != nil {
			t.Fatal(err)
		}
		return cmd.Process.Pid
	}
	// cpu is the one CPU of all threads of pid.
	cpu := func(pid int) (set unix.CPUSet) {
		t.Helper()
		threads, err := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/task")
		if err != nil || len(threads) < 4 {
			t.Fatalf("%d threads, %v", len(threads), err)
		}
		for i, th := range threads {
			tid, _ := strconv.Atoi(th.Name())
			var got unix.CPUSet
			if err := unix.SchedGetaffinity(tid, &got); err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				set = got
			}
			if got.Count() != 1 || got != set {
				t.Errorf("thread %d of %d may use %d CPUs, the same one: %t", i, len(threads), got.Count(), got == set)
			}
		}
		return set
	}
	var next atomic.Uint32
	turn := func() uint32 { return next.Add(1) - 1 }
	a, b := start(), start()
	for _, pid := range []int{a, b} {
		if err := pinProcess(pid, turn); err != nil {
			t.Fatal(err)
		}
	}
	onA := cpu(a)
	if onA == cpu(b) {
		t.Error("both processes are on the same CPU")
	}
	if err := pinProcess(a, turn); err != nil || cpu(a) != onA || next.Load() != 2 {
		t.Errorf("the second time moved it: %v", err)
	}
	if err := pinProcess(1<<30, turn); err == nil {
		t.Error("no error for a process that is not there")
	}
}

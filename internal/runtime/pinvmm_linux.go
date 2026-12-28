package runtime

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// pinProcess leaves all threads of a process one of the CPUs that its first one
// may use. A process that has only one keeps it.
func pinProcess(pid int, turn func() uint32) error {
	var may, one unix.CPUSet
	if err := unix.SchedGetaffinity(pid, &may); err != nil {
		return fmt.Errorf("the CPUs of process %d: %w", pid, err)
	}
	n := may.Count()
	if n == 0 {
		return fmt.Errorf("process %d has no CPU", pid)
	}
	skip := 0
	if n > 1 {
		skip = int(turn() % uint32(n))
	}
	for cpu := 0; ; cpu++ {
		if may.IsSet(cpu) {
			if skip == 0 {
				one.Set(cpu)
				break
			}
			skip--
		}
	}
	// The first thread before the others are listed: those it starts from now on
	// are where it is.
	if err := unix.SchedSetaffinity(pid, &one); err != nil {
		return fmt.Errorf("keep process %d on one CPU: %w", pid, err)
	}
	threads, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return err
	}
	for _, t := range threads {
		tid, err := strconv.Atoi(t.Name())
		if err != nil {
			return err
		}
		if err := unix.SchedSetaffinity(tid, &one); err != nil && !errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("keep thread %d on one CPU: %w", tid, err)
		}
	}
	return nil
}

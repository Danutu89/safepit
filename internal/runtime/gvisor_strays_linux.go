//go:build linux

package runtime

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// killStrays ends the processes of a container that runsc doesn't know of any
// more. A runsc create that was cut (the node killed, its request cancelled)
// starts the sentry and the gofer before it writes the state of the container,
// and runsc delete --force then answers that all is well and leaves them. They
// are known by the overlay of their sandbox in their arguments, which is in the
// data directory of this node and of no other sandbox.
func killStrays(overlay string, wait time.Duration) error {
	mark := []byte("--overlay2=root:dir=" + overlay + ",")
	end := time.Now().Add(wait)
	for {
		pids := straysOf(mark)
		if len(pids) == 0 {
			return nil
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if time.Now().After(end) {
			return fmt.Errorf("runtime/gvisor: processes %v of a container that runsc doesn't know don't end", pids)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// straysOf lists the processes with mark among their arguments. One that has
// ended and waits for its parent has none.
func straysOf(mark []byte) []int {
	paths, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	var pids []int
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil || !bytes.Contains(b, mark) {
			continue
		}
		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(p)))
		if err == nil && pid != os.Getpid() {
			pids = append(pids, pid)
		}
	}
	return pids
}

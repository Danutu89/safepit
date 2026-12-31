package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ExitChecker is implemented by runtimes that can tell when a sandbox ended
// without Destroy: killed for its memory, or shut down from the inside.
type ExitChecker interface {
	// Exited reports whether the sandbox has ended, and why, in words its
	// owner may read. It is cheap while the sandbox lives. What is left of an
	// ended one still needs a Destroy, and the reason is lost with it.
	Exited(id string) (reason string, exited bool)
}

// ExitDetailer is implemented by runtimes that know more about the end of a
// sandbox than its owner is told.
type ExitDetailer interface {
	// ExitDetails tells, for the log of the node, how the process of an ended
	// sandbox exited and the last that it and the guest said, or "".
	ExitDetails(id string) string
}

// maxExitDetails bounds what a guest can put in the log of its node.
const maxExitDetails = 1500

const (
	exitedByItself   = "it stopped by itself"
	exitedNodeMemory = "its node ran out of memory"
)

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// exitReason tells why a sandbox ended from its cgroup's memory events: the
// file memory.events (cgroup v2) or memory.oom_control (v1).
func exitReason(events string, spec Spec) string {
	b, err := os.ReadFile(events)
	if err != nil {
		return exitedByItself
	}
	count := map[string]int{}
	for line := range strings.Lines(string(b)) {
		if name, v, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			if n, err := strconv.Atoi(v); err == nil {
				count[name] = n
			}
		}
	}
	if count["oom_kill"] == 0 {
		return exitedByItself
	}
	// v2 also counts how often the group reached its own limit. Without that,
	// the kernel chose it because the machine, or a group above, was full.
	if own, ok := count["oom"]; ok && own == 0 {
		return exitedNodeMemory
	}
	return fmt.Sprintf("it ran out of memory (%d MiB)", effectiveMemoryMiB(spec))
}

// Exited implements ExitChecker. The container's processes hold the pipe that
// runsc's output goes to, so its end is theirs. A guest could close it and
// live on: only one that doesn't listen any more either has ended.
func (g *GVisor) Exited(id string) (string, bool) {
	in, err := g.get(id)
	if err != nil || in.output == nil || !closed(in.output) {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, err := dialGuestSocket(ctx, filepath.Join(in.sockDir, gvAgentSock))
	if err == nil {
		c.Close()
		return "", false
	}
	if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	return exitReason(g.memoryEvents(id), in.spec), true
}

// cgroup is where runsc puts a sandbox, for v1 below each controller. The bundle
// names no cgroup, so runsc makes one named after the id.
func (g *GVisor) cgroup(id string) (dir string, v2 bool) {
	root := filepath.Join("/", g.hostRoot, "sys/fs/cgroup")
	_, err := os.Stat(filepath.Join(root, "cgroup.controllers"))
	return filepath.Join(root, id), err == nil
}

// memoryEvents is where the kernel counts what happened to the sandbox's
// memory.
func (g *GVisor) memoryEvents(id string) string {
	dir, v2 := g.cgroup(id)
	if v2 {
		return filepath.Join(dir, "memory.events")
	}
	return filepath.Join(filepath.Dir(dir), "memory", id, "memory.oom_control")
}

// Exited implements ExitChecker: the VMM ends when the guest shuts down.
func (f *Firecracker) Exited(id string) (string, bool) {
	in, err := f.get(id)
	if err != nil {
		return "", false
	}
	f.mu.Lock()
	lost := in.lost
	f.mu.Unlock()
	if lost != "" {
		return lost, true
	}
	p, ok := in.proc.(watchedVMM)
	if !ok || !closed(p.exited()) {
		return "", false
	}
	if !in.layout.jailed {
		return exitedByItself, true // it has no cgroup of its own
	}
	return exitReason(filepath.Join(f.cgroup(id), "memory.events"), f.specOf(in)), true
}

// ExitDetails implements ExitDetailer. A VMM that the node adopted isn't its
// child, so nothing is known of its exit.
func (f *Firecracker) ExitDetails(id string) string {
	in, err := f.get(id)
	if err != nil {
		return ""
	}
	p, ok := in.proc.(*execProcess)
	if !ok || !closed(p.done) {
		return ""
	}
	select { // the last of it may still be on its way
	case <-p.consoleRead:
	case <-time.After(100 * time.Millisecond):
	}
	how := "exit status 0"
	if p.err != nil {
		how = p.err.Error()
	}
	out := p.console.String()
	if extra := len(out) - maxExitDetails; extra > 0 {
		out = "..." + out[extra:]
	}
	return "VMM: " + how + "; console: " + out
}

// Exited implements ExitChecker, for a sandbox whose agent is a process.
func (l *Local) Exited(id string) (string, bool) {
	in, err := l.get(id)
	if err != nil || in.exited == nil || !closed(in.exited) {
		return "", false
	}
	return exitedByItself, true
}

var (
	_ ExitChecker = (*GVisor)(nil)
	_ ExitChecker = (*Firecracker)(nil)
	_ ExitChecker = (*Local)(nil)

	_ ExitDetailer = (*Firecracker)(nil)
)

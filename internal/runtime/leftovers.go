package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A node that was killed leaves its sandboxes' files behind and, since VMMs
// and containers are not its children for the kernel's purposes (jailed VMMs
// live in cgroups of their own), possibly the sandboxes themselves, running
// with nobody to watch them. The next node clears them when it opens the
// runtime. The lock makes sure they are not those of a node still running.

const lockName = ".lock"

// lockDir takes the directory of a runtime for this process, until the
// returned file is closed.
func lockDir(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("runtime: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("runtime: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("runtime: %s is used by another sp node on this machine: give each its own --data-dir", dir)
		}
		return nil, fmt.Errorf("runtime: lock %s: %w", dir, err)
	}
	return f, nil
}

// leftovers lists the directories a previous node left in dir.
func leftovers(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("runtime: %w", err)
	}
	var names []string
	for _, e := range entries {
		// No sandbox id starts with a dot: those are the runtime's own.
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// sweep removes the sandboxes of a previous node. Without the jailer they are
// <DataDir>/<id>; with it, <DataDir>/<firecracker binary>/<id>/root.
func (f *Firecracker) sweep(proc string) error {
	names, err := leftovers(f.DataDir)
	if err != nil {
		return err
	}
	return f.sweepNames(proc, names)
}

// sweepNames removes these directories of a previous node, and its sockets.
func (f *Firecracker) sweepNames(proc string, names []string) error {
	socks, _ := filepath.Glob(filepath.Join(f.DataDir, ".egress-*"))
	for _, s := range socks {
		_ = os.Remove(s)
	}
	for _, name := range names {
		dir := filepath.Join(f.DataDir, name)
		jails, err := filepath.Glob(filepath.Join(dir, "*", "root"))
		if err != nil {
			return err
		}
		for _, jail := range jails {
			id := filepath.Base(filepath.Dir(jail))
			if err := removeCgroup(filepath.Join(f.cgroupRoot(), name, id)); err != nil {
				return fmt.Errorf("runtime/firecracker: sandbox %s of a previous node: %w", id, err)
			}
		}
		if err := killIn(proc, dir); err != nil {
			return fmt.Errorf("runtime/firecracker: sandbox %s of a previous node: %w", name, err)
		}
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("runtime/firecracker: sandbox %s of a previous node: %w", name, err)
		}
	}
	return nil
}

func (g *GVisor) sweep() error {
	// First: a runsc create of the previous node may still run, and would make
	// its container after the rest of the sweep.
	ran := g.killStrays("")
	names, err := leftovers(g.DataDir)
	if err != nil {
		return err
	}
	for _, id := range ran {
		if !slices.Contains(names, id) {
			names = append(names, id)
		}
	}
	for _, id := range names {
		if err := g.discard(context.Background(), g.newInst(Spec{ID: id})); err != nil {
			return fmt.Errorf("runtime/gvisor: sandbox %s of a previous node: %w", id, err)
		}
		g.removeEmptyCgroup(id)
	}
	return nil
}

// untilGone repeats step until it has nothing left to do.
func untilGone(step func() (done bool, err error)) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		done, err := step()
		if done || time.Now().After(deadline) {
			return err
		}
		time.Sleep(fcPollInterval)
	}
}

// removeCgroup kills what still runs in a cgroup and removes it.
func removeCgroup(dir string) error {
	return untilGone(func() (bool, error) {
		procs, _ := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		for _, s := range strings.Fields(string(procs)) {
			if pid, err := strconv.Atoi(s); err == nil && pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		err := syscall.Rmdir(dir)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return !errors.Is(err, syscall.EBUSY), fmt.Errorf("remove cgroup %s: %w", dir, err)
	})
}

// killIn kills the processes whose working directory is dir: the VMMs that run
// without the jailer.
func killIn(proc, dir string) error {
	// The kernel shows the working directory without symlinks.
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	return untilGone(func() (bool, error) {
		cwds, err := filepath.Glob(filepath.Join(proc, "[0-9]*", "cwd"))
		if err != nil {
			return true, err
		}
		found := 0
		for _, c := range cwds {
			if cwd, err := os.Readlink(c); err != nil || cwd != dir {
				continue
			}
			if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(c))); err == nil && pid != os.Getpid() {
				found = pid
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		if found == 0 {
			return true, nil
		}
		return false, fmt.Errorf("process %d still runs in %s", found, dir)
	})
}

// StopLeftovers stops the microVMs that a node on dataDir left running, and
// deletes their files, as the next node would when it doesn't adopt them. It
// reports how many there were. The node must be stopped: it holds the lock.
func StopLeftovers(dataDir string) (int, error) {
	vms := filepath.Join(dataDir, "vms")
	if _, err := os.Stat(vms); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	lock, err := lockDir(vms)
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	mounts, _ := os.ReadFile("/proc/mounts")
	f := &Firecracker{DataDir: vms, CgroupRoot: writableCgroup2(string(mounts))}
	names, err := leftovers(vms)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, name := range names {
		jails, _ := filepath.Glob(filepath.Join(vms, name, "*", "root"))
		count += max(len(jails), 1)
	}
	return count, f.sweepNames("/proc", names)
}

package runtime

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"syscall"
)

// Successor is implemented by runtimes that a new process of the node can take
// over from one that still runs (docs/design/UPGRADES.md). The old process
// settles, and the new one opens the runtime with its lock (Options.Lock) and
// adopts the sandboxes. What Open deletes or starts otherwise waits for Own:
// until then the old process may go on as if nothing had been.
type Successor interface {
	// LockFile returns a copy of the lock on the runtime's directory.
	LockFile() (*os.File, error)
	// Movable says why a sandbox can't be handed over, nil when it can.
	Movable(id string) error
	// Output returns a copy of what the next process needs to read what a
	// sandbox writes (Kept.Output), nil when it finds that itself.
	Output(id string) (*os.File, error)
	// Settle ends what is only there for later sandboxes. The caller has seen
	// to it that no sandbox starts, ends or is copied until Unsettle.
	Settle()
	Unsettle()
	// Own does what Open left out, once the process that opened the runtime
	// with Options.Lock has it for itself.
	Own() error
	// Retire has the old process let go of everything, without ending a
	// sandbox: connections that are open stay. Close does nothing more.
	Retire()
}

// takeLock is lockDir, or with lock the one that another process hands over.
func takeLock(dir string, lock *os.File) (*os.File, error) {
	if lock == nil {
		return lockDir(dir)
	}
	have, err := lock.Stat()
	if err != nil {
		return nil, fmt.Errorf("runtime: the lock that was handed over: %w", err)
	}
	want, err := os.Stat(lockPath(dir))
	if err != nil {
		return nil, fmt.Errorf("runtime: %w", err)
	}
	if !os.SameFile(have, want) {
		return nil, fmt.Errorf("runtime: the lock that was handed over is not that of %s", dir)
	}
	return lock, nil
}

func copyFile(f *os.File) (*os.File, error) {
	if f == nil {
		return nil, errors.New("runtime: it has no lock")
	}
	// Not f.Fd: a read under way would then keep f from being closed.
	c, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	fd := -1
	var dupErr error
	if err := c.Control(func(of uintptr) { fd, dupErr = syscall.Dup(int(of)) }); err != nil {
		return nil, err
	}
	if dupErr != nil {
		return nil, os.NewSyscallError("dup", dupErr)
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), f.Name()), nil
}

// ---- Firecracker ----

// LockFile implements Successor.
func (f *Firecracker) LockFile() (*os.File, error) { return copyFile(f.lock) }

// Movable implements Successor.
func (f *Firecracker) Movable(id string) error {
	_, err := f.Keep(id)
	if errors.Is(err, ErrNotKept) {
		return errors.New("it runs without the jailer, and ends with its node")
	}
	return err
}

// Output implements Successor: the console is found through the VMM's process.
func (f *Firecracker) Output(string) (*os.File, error) { return nil, nil }

// Settle implements Successor: the ready VMs go, and no template snapshot or
// disk is being made any more.
func (f *Firecracker) Settle() {
	for _, vms := range f.endReady() {
		for _, vm := range vms {
			f.dropReady(vm)
		}
	}
	f.closeWarm()
}

// Unsettle implements Successor.
func (f *Firecracker) Unsettle() {
	if !f.TemplateSnapshots {
		return
	}
	w := &f.warm
	w.mu.Lock()
	w.closed = false
	w.mu.Unlock()
	f.startWarm()
	p := &f.ready
	p.mu.Lock()
	limit, memory := p.limit, p.maxMemory
	p.closed = false
	p.mu.Unlock()
	if limit > 0 {
		f.openReady(limit, int(memory>>20))
	}
}

// Own implements Successor.
func (f *Firecracker) Own() error {
	var errs []error
	for _, do := range f.later {
		if err := do(); err != nil {
			errs = append(errs, err)
		}
	}
	f.later = nil
	return errors.Join(errs...)
}

// Retire implements Successor.
func (f *Firecracker) Retire() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retired = true
	for _, in := range f.insts {
		// The new process reads the console now: two would each get a part.
		if p, ok := in.proc.(interface{ stopConsole() }); ok {
			p.stopConsole()
		}
	}
	if f.lock != nil {
		f.lock.Close()
	}
}

// ---- Local ----

// A sandbox of the local runtime is a child of its node, and ends with it.

// LockFile implements Successor: there is none.
func (l *Local) LockFile() (*os.File, error) { return nil, nil }

// Movable implements Successor.
func (l *Local) Movable(string) error {
	return errors.New("a sandbox of the runtime local ends with its node")
}

// Output implements Successor.
func (l *Local) Output(string) (*os.File, error) { return nil, nil }

// Settle implements Successor.
func (l *Local) Settle() {}

// Unsettle implements Successor.
func (l *Local) Unsettle() {}

// Own implements Successor.
func (l *Local) Own() error { return nil }

// Retire implements Successor.
func (l *Local) Retire() {
	if err := l.Close(); err != nil {
		slog.Warn("a sandbox of the local runtime is still there", "err", err)
	}
}

var (
	_ Successor = (*Firecracker)(nil)
	_ Successor = (*Local)(nil)
)

//go:build linux

package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// realProcs reads /proc of the machine.
type realProcs struct{}

func (realProcs) bootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", errors.New("the kernel gives no boot id")
	}
	return id, nil
}

func (realProcs) inspect(pid int) (procInfo, error) {
	var info procInfo
	dir := "/proc/" + strconv.Itoa(pid)
	stat, err := os.ReadFile(dir + "/stat")
	if err != nil {
		return info, err
	}
	// The name in parentheses may hold anything, the fields come after it.
	i := strings.LastIndexByte(string(stat), ')')
	fields := strings.Fields(string(stat[i+1:]))
	if i < 0 || len(fields) < 20 {
		return info, errors.New("can't read its start time")
	}
	if info.StartTime, err = strconv.ParseUint(fields[19], 10, 64); err != nil { // field 22
		return info, err
	}
	status, err := os.ReadFile(dir + "/status")
	if err != nil {
		return info, err
	}
	info.UID = -1
	for line := range strings.Lines(string(status)) {
		if v, ok := strings.CutPrefix(line, "Uid:"); ok {
			ids := strings.Fields(v)
			// Real, effective, saved and filesystem: all the sandbox's.
			if len(ids) == 4 && ids[0] == ids[1] && ids[1] == ids[2] && ids[2] == ids[3] {
				info.UID, _ = strconv.Atoi(ids[0])
			}
		}
	}
	cg, err := os.ReadFile(dir + "/cgroup")
	if err != nil {
		return info, err
	}
	for line := range strings.Lines(string(cg)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			info.Cgroup = v
		}
	}
	var st unix.Stat_t
	if err := unix.Stat(dir+"/exe", &st); err != nil {
		return info, err
	}
	info.ExeDev, info.ExeIno = uint64(st.Dev), st.Ino
	if unix.Stat(dir+"/fd/1", &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFIFO {
		info.Console = st.Ino
	}
	return info, nil
}

func (realProcs) attach(pid int) (Process, error) {
	fd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if errors.Is(err, unix.EINVAL) { // before Linux 5.10
		if fd, err = unix.PidfdOpen(pid, 0); err == nil {
			err = unix.SetNonblock(fd, true)
			if err != nil {
				unix.Close(fd)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("pidfd_open: %w", err)
	}
	p := &pidfdProcess{pidNum: pid, f: os.NewFile(uintptr(fd), "pidfd"), done: make(chan struct{})}
	go p.watch()
	return p, nil
}

func (realProcs) openConsole(pid int, ino uint64) (*os.File, error) {
	// Opening the pipe through /proc gives another end of it: one for reading.
	fd, err := unix.Open("/proc/"+strconv.Itoa(pid)+"/fd/1", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO || st.Ino != ino {
		unix.Close(fd)
		return nil, errors.Join(err, errors.New("it is not the pipe the node gave it"))
	}
	return os.NewFile(uintptr(fd), "console"), nil
}

func (realProcs) peer(path string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), fcAPITimeout)
	defer cancel()
	c, err := dialGuestSocket(ctx, path)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a Unix socket")
	}
	rc, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := rc.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return int(cred.Pid), nil
}

func (realProcs) inCgroup(dir string) []int { return cgroupPIDs(dir) }

// pidfdProcess is a VMM that a previous node started: not a child of this
// process, so it is watched, signalled and waited for through a pidfd.
type pidfdProcess struct {
	pidNum  int
	f       *os.File
	done    chan struct{}
	console console
	once    sync.Once
}

func (p *pidfdProcess) pid() int                { return p.pidNum }
func (p *pidfdProcess) exited() <-chan struct{} { return p.done }
func (p *pidfdProcess) swapped() bool           { return swappedPID(p.pidNum) }
func (p *pidfdProcess) readConsole(r *os.File)  { go readConsole(&p.console, r) }
func (p *pidfdProcess) stopConsole()            { p.console.stop() }

// watch closes done when the process ends: a pidfd is readable then. It waits
// in the runtime's poller, not in a thread of its own.
func (p *pidfdProcess) watch() {
	defer close(p.done)
	rc, err := p.f.SyscallConn()
	if err != nil {
		return
	}
	ready := func(fd uintptr, timeout int) bool {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, timeout)
		return err != nil && err != unix.EINTR || n > 0
	}
	err = rc.Read(func(fd uintptr) bool { return ready(fd, 0) })
	if err != nil && !errors.Is(err, os.ErrClosed) {
		// A pidfd the poller did not take: a thread waits for it.
		_ = rc.Control(func(fd uintptr) {
			for !ready(fd, -1) {
			}
		})
	}
}

func (p *pidfdProcess) Kill() error {
	rc, err := p.f.SyscallConn()
	if err != nil {
		return err
	}
	var sigErr error
	if err := rc.Control(func(fd uintptr) {
		sigErr = unix.PidfdSendSignal(int(fd), unix.SIGKILL, nil, 0)
	}); err != nil {
		return err
	}
	if errors.Is(sigErr, unix.ESRCH) {
		return nil
	}
	return sigErr
}

func (p *pidfdProcess) Wait() error {
	<-p.done
	return nil
}

func (p *pidfdProcess) Close() error {
	var err error
	p.once.Do(func() { err = p.f.Close() })
	return err
}

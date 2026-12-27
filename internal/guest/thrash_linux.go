package guest

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// WatchMemory has the kernel's OOM killer end a process, usually the largest,
// when the VM hangs for want of memory. It returns only when it can't watch.
func WatchMemory(log *slog.Logger) {
	// It has to run when no other program can.
	if err := lockProgram(); err != nil {
		log.Warn("memory: the agent may be slow when it runs out", "err", err)
	}
	err := watchPressure(func(now time.Time, t *thrash) error {
		b, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return err
		}
		available, total := memAvailable(b)
		if !t.stalled(now, available, total) {
			return nil
		}
		log.Warn("memory: the sandbox hangs without any left: the kernel ends a process", "available_kib", available, "total_kib", total)
		return os.WriteFile("/proc/sysrq-trigger", []byte("f"), 0o200)
	})
	log.Warn("memory: a sandbox that runs out of it may hang", "err", err)
}

// watchPressure calls stalled after each window in which programs waited for
// memory. An idle VM is not woken for it.
func watchPressure(stalled func(time.Time, *thrash) error) error {
	fd, err := unix.Open("/proc/pressure/memory", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("the kernel was not started with psi=1: %w", err)
	}
	defer unix.Close(fd)
	trigger := fmt.Sprintf("some %d %d\x00", thrashStall.Microseconds(), thrashWindow.Microseconds())
	if _, err := unix.Write(fd, []byte(trigger)); err != nil {
		return fmt.Errorf("pressure trigger: %w", err)
	}
	var t thrash
	for {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLPRI}}
		if _, err := unix.Poll(fds, -1); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return err
		}
		if fds[0].Revents&unix.POLLERR != 0 {
			return errors.New("the kernel dropped the pressure trigger")
		}
		if err := stalled(time.Now(), &t); err != nil {
			return err
		}
	}
}

// memAvailable reads two lines of /proc/meminfo, in KiB.
func memAvailable(meminfo []byte) (available, total uint64) {
	for line := range bytes.Lines(meminfo) {
		f := bytes.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch string(f[0]) {
		case "MemAvailable:":
			available, _ = strconv.ParseUint(string(f[1]), 10, 64)
		case "MemTotal:":
			total, _ = strconv.ParseUint(string(f[1]), 10, 64)
		}
	}
	return available, total
}

const mlockOnFault = 1 // MLOCK_ONFAULT, which x/sys/unix lacks

// lockProgram keeps the parts of this program in memory that it has used, once
// it has: they come from its file, so the kernel would drop them.
func lockProgram() error {
	exe, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return err
	}
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return err
	}
	locked := false
	for line := range strings.Lines(string(maps)) {
		// 00400000-00a4d000 r-xp 00000000 fe:00 1234    /usr/sbin/guest-agent
		f := strings.Fields(line)
		if len(f) != 6 || f[5] != exe {
			continue
		}
		from, to, _ := strings.Cut(f[0], "-")
		start, err := strconv.ParseUint(from, 16, 64)
		if err != nil {
			return err
		}
		end, err := strconv.ParseUint(to, 16, 64)
		if err != nil {
			return err
		}
		if _, _, errno := unix.Syscall(unix.SYS_MLOCK2, uintptr(start), uintptr(end-start), mlockOnFault); errno != 0 {
			return fmt.Errorf("mlock: %w", errno)
		}
		locked = true
	}
	if !locked {
		return errors.New("its file is not in /proc/self/maps")
	}
	return nil
}

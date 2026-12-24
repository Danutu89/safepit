package guest

import (
	"bytes"
	"encoding/binary"
	"os"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// fionread asks how much there is to read; it is FIONREAD by its other name.
const fionread = unix.TIOCINQ

// maxStopRounds bounds killTree against something that forks faster than it
// is stopped; whatever has been found by then is killed.
const maxStopRounds = 50

// killTree ends the process group of pid and what its members started in
// groups and sessions of their own: `su user -c …` runs its command in a new
// session, where a signal to the group doesn't arrive. Everything found is
// stopped first, so that nothing forks or loses its parent, the only trace of
// where it came from, between the look and the kill.
//
// A daemon whose parents have all exited has no such trace and stays, unless
// its session is that of something found.
func killTree(pid int) {
	holderStart.Lock()
	defer holderStart.Unlock()
	t := procTree{pids: map[int]bool{pid: true}, sessions: map[int]bool{}}
	// The agent, its parents and their session are never part of a command.
	t.ownSession, _ = unix.Getsid(0)
	t.spared = map[int]bool{0: true, 1: true, os.Getpid(): true, os.Getppid(): true}
	stopped := map[int]bool{}
	_ = syscall.Kill(-pid, syscall.SIGSTOP)
	for range maxStopRounds {
		found := false
		for _, p := range t.members() {
			if !stopped[p] {
				stopped[p], found = true, true
				_ = syscall.Kill(p, syscall.SIGSTOP)
			}
		}
		if !found {
			break
		}
	}
	for p := range stopped {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
	killGroup(pid)
}

// procTree is what killTree knows about the processes of one command.
type procTree struct {
	pids       map[int]bool // members, which are also the numbers of their groups
	sessions   map[int]bool // sessions a member is in, without the agent's
	spared     map[int]bool
	ownSession int
}

// members adds what /proc shows now to the tree and returns the members that
// are there.
func (t *procTree) members() []int {
	procs := listProcs()
	var out []int
	for grew := true; grew; {
		grew = false
		out = out[:0]
		for _, p := range procs {
			if t.spared[p.pid] {
				continue
			}
			if !t.pids[p.pid] && !t.pids[p.ppid] && !t.pids[p.pgrp] && !t.sessions[p.session] {
				continue
			}
			out = append(out, p.pid)
			if !t.pids[p.pid] {
				t.pids[p.pid], grew = true, true
			}
			if p.session > 0 && p.session != t.ownSession && !t.sessions[p.session] {
				t.sessions[p.session], grew = true, true
			}
		}
	}
	return out
}

func listProcs() []procStat { return readProcs(func(int) bool { return true }) }

// listGroups is listProcs for the members of the given process groups. It
// opens nothing of the other processes: it runs after every command, and a
// machine may have thousands of them.
func listGroups(pgrps map[int]bool) []procStat {
	return readProcs(func(pid int) bool {
		pgrp, err := unix.Getpgid(pid)
		return err == nil && pgrps[pgrp]
	})
}

// readProcs returns the processes in /proc that want accepts. Only those cost
// an allocation.
func readProcs(want func(pid int) bool) []procStat {
	fd, err := unix.Open("/proc", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(fd)
	var out []procStat
	buf := make([]byte, 8<<10)
	for {
		n, err := unix.ReadDirent(fd, buf)
		if err == unix.EINTR {
			continue
		}
		if err != nil || n <= 0 {
			return out
		}
		for b := buf[:n]; len(b) > 0; {
			var pid int
			if pid, b = nextPid(b); pid == 0 || !want(pid) {
				continue
			}
			stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
			if err != nil {
				continue // exited meanwhile
			}
			if p, ok := parseStat(stat); ok && p.pid == pid {
				out = append(out, p)
			}
		}
	}
}

// nextPid returns the number that names the first entry of b, what getdents
// filled, or 0 when it isn't one, and the entries after it.
func nextPid(b []byte) (pid int, rest []byte) {
	const reclen, name = int(unsafe.Offsetof(unix.Dirent{}.Reclen)), int(unsafe.Offsetof(unix.Dirent{}.Name))
	if len(b) < name {
		return 0, nil
	}
	size := int(binary.NativeEndian.Uint16(b[reclen:]))
	if size < name || size > len(b) {
		return 0, nil
	}
	for _, c := range b[name:size] {
		if c == 0 {
			break
		}
		if c < '0' || c > '9' {
			return 0, b[size:]
		}
		pid = pid*10 + int(c-'0')
	}
	return pid, b[size:]
}

// parseStat reads the start of /proc/<pid>/stat: "pid (name) state ppid pgrp
// session …". The process chooses its name, parentheses and spaces included.
func parseStat(b []byte) (procStat, bool) {
	open, end := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || end < open {
		return procStat{}, false
	}
	f := bytes.Fields(b[end+1:])
	if len(f) < 4 {
		return procStat{}, false
	}
	p := procStat{state: f[0][0]}
	for _, v := range []struct {
		to   *int
		from []byte
	}{{&p.pid, bytes.TrimSpace(b[:open])}, {&p.ppid, f[1]}, {&p.pgrp, f[2]}, {&p.session, f[3]}} {
		n, err := strconv.Atoi(string(v.from))
		if err != nil || n < 0 {
			return procStat{}, false
		}
		*v.to = n
	}
	return p, true
}

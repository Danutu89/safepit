//go:build linux

// Command pid1 is /sbin/guest-agent in TestPID1. Started as PID 1 it is the init in
// Go. Started by an init, it says on stdout what it finds, and tries what an init
// has to do for it.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/guest"
)

func main() {
	switch {
	case len(os.Args) > 2 && os.Args[1] == "mounted":
		check(mounted(os.Args[2:]))
	case slices.Contains(os.Args, "orphan"):
		time.Sleep(50 * time.Millisecond)
	case slices.Contains(os.Args, "parent"):
		check(exec.Command("/proc/self/exe", "orphan").Start())
	case slices.Contains(os.Args, "--init-child"):
		agent()
	default:
		check(guest.RunInit(guest.InitConfig{Hostname: "sandbox", Args: os.Args[1:]}))
	}
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "pid1:", err)
		os.Exit(1)
	}
}

// mounted runs a program for which every mount fails with EBUSY, as one of what is
// mounted already. That is also the only way to show an init another
// /proc/cmdline: the /proc that it mounts would have the machine's.
func mounted(args []string) error {
	runtime.LockOSThread() // the filter is of this thread, which exec keeps
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}, // the number of the system call
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: unix.SYS_MOUNT, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EBUSY)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog)), 0, 0); err != nil {
		return err
	}
	return unix.Exec(args[0], args, os.Environ())
}

func agent() {
	found := map[string]any{"args": os.Args, "uid": os.Getuid(), "parent": os.Getppid()}
	env := os.Environ()
	slices.Sort(env)
	found["env"] = env
	found["hostname"], _ = os.Hostname()
	found["cwd"], _ = os.Getwd()
	for _, f := range []string{"/etc/hosts", "/proc/1/comm", "/sys/class/net/lo/flags"} {
		b, err := os.ReadFile(f)
		found[f] = fmt.Sprint(string(b), err)
	}
	for _, f := range []string{"/dev/fd", "/dev/stdin", "/dev/stdout", "/dev/stderr"} {
		found[f], _ = os.Readlink(f)
	}
	tmp, err := os.Lstat("/tmp")
	check(err)
	left, err := os.ReadDir("/tmp")
	found["/tmp"] = fmt.Sprint(tmp.Mode(), left, err)
	// On the disk, and not on a tmpfs: of the same file system as /.
	var tmpFS, rootFS syscall.Statfs_t
	check(syscall.Statfs("/tmp", &tmpFS))
	check(syscall.Statfs("/", &rootFS))
	found["/tmp on /"] = tmpFS.Type == rootFS.Type && tmpFS.Fsid == rootFS.Fsid

	// Target, type and options, without the numbers that differ each time.
	var mounts []string
	info, err := os.ReadFile("/proc/self/mountinfo")
	check(err)
	for line := range strings.Lines(string(info)) {
		f := strings.Fields(line)
		dash := slices.Index(f, "-")
		source := f[dash+2]
		if f[4] == "/" || strings.HasPrefix(f[4], "/proc/") {
			source = ""
		}
		mounts = append(mounts, strings.Join([]string{f[4], f[5], f[dash+1], source, f[dash+3]}, " "))
	}
	found["mounts"] = mounts

	// What an exec hands down.
	status, err := os.ReadFile("/proc/self/status")
	check(err)
	for line := range strings.Lines(string(status)) {
		if k, v, _ := strings.Cut(line, ":"); slices.Contains([]string{"SigIgn", "CapEff", "NoNewPrivs", "Groups"}, k) {
			found[k] = strings.TrimSpace(v)
		}
	}
	var fs syscall.Statfs_t
	check(syscall.Statfs("/", &fs))
	found["MiB"] = fs.Blocks * uint64(fs.Bsize) >> 20
	// The first files that a process opens tell which it was given.
	fds, err := os.ReadDir("/proc/self/fd")
	check(err)
	for _, fd := range fds {
		if to, err := os.Readlink("/proc/self/fd/" + fd.Name()); err == nil && !strings.HasPrefix(to, "/proc/") && !strings.HasPrefix(to, "anon_inode:") {
			to, _, _ = strings.Cut(to, "[")
			found["fd "+fd.Name()] = to
		}
	}

	// An orphan is for PID 1 to reap.
	check(exec.Command("/proc/self/exe", "parent").Run())
	found["reaped"] = false
	for range 500 {
		procs, err := filepath.Glob("/proc/[0-9]*")
		check(err)
		if len(procs) == 2 {
			found["reaped"] = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// What PID 1 is told to end with comes to the agent.
	var got []string
	c := make(chan os.Signal, 4)
	signal.Notify(c)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		check(syscall.Kill(1, sig))
		for wait := time.After(5 * time.Second); ; {
			select {
			case s := <-c:
				if s == syscall.SIGURG || s == syscall.SIGCHLD { // of the Go runtime, and of the orphan's parent
					continue
				}
				got = append(got, s.String())
			case <-wait:
				got = append(got, "nothing")
			}
			break
		}
	}
	found["signals"] = got
	check(json.NewEncoder(os.Stdout).Encode(found))
	os.Exit(3)
}

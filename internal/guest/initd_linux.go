//go:build linux

package guest

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// RunInit is the PID 1 companion: it mounts the minimal filesystems, sets the
// hostname and brings up loopback, then re-execs itself with --init-child to
// run the actual agent. It forwards SIGTERM/SIGINT to the agent and reaps
// every child with wait4(-1, ...), so orphaned grandchildren are collected
// here without racing the agent's own exec.Cmd.Wait. When the agent exits it
// syncs and powers the VM off (Firecracker treats that as VM exit).
func RunInit(cfg InitConfig) error {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	if err := mountAll(log); err != nil {
		return err
	}
	if err := emptyTmp("/tmp"); err != nil {
		log.Error("init: /tmp", "err", err)
	}
	preventThrashing(log, "/sys/kernel/mm/lru_gen")

	hostname := hostnameFromCmdline()
	if hostname == "" {
		hostname = cfg.Hostname
	}
	if hostname == "" {
		hostname = "sandbox"
	}
	if err := unix.Sethostname([]byte(hostname)); err != nil {
		log.Warn("init: sethostname", "hostname", hostname, "err", err)
	}
	if !TemplateBoot() { // its sandboxes get names of their own
		ensureHostsEntry(log, hostname)
	}
	if err := bringUpLoopback(); err != nil {
		return fmt.Errorf("init: bring up lo: %w", err)
	}
	if hasCmdlineFlag("safepit.resize=1") {
		// The runtime extended the disk to the sandbox's quota; the filesystem
		// still has the template's size.
		if err := growRootfs(); err != nil {
			log.Error("init: grow rootfs, the sandbox keeps the template's size", "err", err)
		}
	}

	ws, err := superviseAgent(log, childArgs(cfg.Args), initEnv(os.Environ()))
	if err != nil {
		return fmt.Errorf("init: %w", err)
	}
	log.Info("init: agent exited, powering off", "status", ws)

	unix.Sync()
	if err := unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF); err != nil {
		return fmt.Errorf("init: power off: %w", err)
	}
	return nil
}

// RunContainerInit is PID 1 of a container (gVisor): the runtime prepared the
// system already, so what is left of an init's work is to run the agent as a
// child, with --container-child, and reap orphans. The agent cannot reap them
// itself: a wait for any child would race exec.Cmd.Wait. It returns the
// agent's exit code.
func RunContainerInit(cfg InitConfig) (int, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	// runsc makes it 0755; programs that aren't root need it too (Postgres).
	if err := os.Chmod("/dev/shm", 0o777|os.ModeSticky); err != nil {
		log.Warn("init: /dev/shm", "err", err)
	}
	ws, err := superviseAgent(log, append(slices.Clone(cfg.Args), "--container-child"), os.Environ())
	if err != nil {
		return 1, fmt.Errorf("init: %w", err)
	}
	if ws.Signaled() {
		return 128 + int(ws.Signal()), nil
	}
	return ws.ExitStatus(), nil
}

// superviseAgent runs this binary again as the agent, forwards SIGTERM and
// SIGINT to it, and reaps every child of PID 1 until the agent exits.
func superviseAgent(log *slog.Logger, args, env []string) (unix.WaitStatus, error) {
	cmd := exec.Command("/proc/self/exe", args...)
	cmd.Args[0] = "guest-agent"
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start agent: %w", err)
	}
	child := cmd.Process.Pid
	log.Info("init: agent started", "pid", child)

	sigc := make(chan os.Signal, 8)
	signal.Notify(sigc, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		for sig := range sigc {
			if s, ok := sig.(syscall.Signal); ok {
				_ = unix.Kill(child, s)
			}
		}
	}()

	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, 0, nil)
		switch {
		case errors.Is(err, unix.EINTR):
		case errors.Is(err, unix.ECHILD):
			return 0, nil
		case err != nil:
			return 0, fmt.Errorf("wait4: %w", err)
		case pid == child:
			return ws, nil
		}
		// Anything else was an orphan, now reaped.
	}
}

type mountSpec struct {
	source string
	target string
	fstype string
	data   string
	// optional: only what runs in the sandbox may miss it, never the agent.
	optional bool
}

// mountAll mounts the filesystems the agent and its commands need. EBUSY is
// ignored so a second mount (or an already pre-mounted target) is a no-op.
//
// What is in a tmpfs takes memory that the kernel can't get back, as the guest
// has no swap. So /tmp, where programs leave gigabytes, stays on the disk, and
// the others get less than the default, half of the memory each.
func mountAll(log *slog.Logger) error {
	specs := []mountSpec{
		{source: "proc", target: "/proc", fstype: "proc"},
		{source: "sysfs", target: "/sys", fstype: "sysfs"},
		{source: "devtmpfs", target: "/dev", fstype: "devtmpfs", data: "mode=0755"},
		{source: "devpts", target: "/dev/pts", fstype: "devpts", data: "mode=0620,ptmxmode=0666"},
		{source: "tmpfs", target: "/dev/shm", fstype: "tmpfs", data: "mode=1777,size=25%"},
		{source: "tmpfs", target: "/run", fstype: "tmpfs", data: "mode=0755,size=20%"},
		// For Docker (templates/docker); a guest kernel may have no cgroups.
		{source: "cgroup2", target: "/sys/fs/cgroup", fstype: "cgroup2", data: "nsdelegate", optional: true},
	}
	for _, m := range specs {
		err := os.MkdirAll(m.target, 0o755)
		if err == nil {
			err = unix.Mount(m.source, m.target, m.fstype, 0, m.data)
		}
		switch {
		case errors.Is(err, unix.EBUSY):
			continue
		case err != nil && m.optional:
			log.Info("init: not mounted", "target", m.target, "fstype", m.fstype, "err", err)
			continue
		case err != nil:
			return fmt.Errorf("init: mount %s on %s: %w", m.fstype, m.target, err)
		}
		log.Debug("init: mounted", "target", m.target, "fstype", m.fstype)
	}
	return linkDevFDs("/dev")
}

// emptyTmp makes dir an empty directory for everyone's temporary files, whatever
// the build of the image left there.
func emptyTmp(dir string) error {
	if fi, err := os.Lstat(dir); err == nil && !fi.IsDir() {
		if err := os.Remove(dir); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	left, err := os.ReadDir(dir)
	for _, f := range left {
		err = errors.Join(err, os.RemoveAll(filepath.Join(dir, f.Name())))
	}
	return errors.Join(err, os.Chmod(dir, 0o777|os.ModeSticky))
}

// workingSetTTL is how recently used memory has to be for the kernel to keep it.
const workingSetTTL = "1000" // ms, the kernel's own advice

// preventThrashing has the kernel end a process once what was in use a moment
// ago no longer fits in memory. Otherwise it drops the code of running programs
// and reads it back, for ever: all CPUs are busy, no process gets anywhere, and
// the agent doesn't answer. dir is the multi-gen LRU's, which the guest kernel
// may lack.
func preventThrashing(log *slog.Logger, dir string) {
	for _, f := range [][2]string{{"min_ttl_ms", workingSetTTL}, {"enabled", "y"}} {
		if err := os.WriteFile(filepath.Join(dir, f[0]), []byte(f[1]), 0o200); err != nil {
			log.Warn("init: a guest that runs out of memory may hang", "err", err)
			return
		}
	}
}

// hostnameFromCmdline returns the value of safepit.hostname= on /proc/cmdline.
func hostnameFromCmdline() string {
	b, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return ""
	}
	for _, f := range strings.Fields(string(b)) {
		if v, ok := strings.CutPrefix(f, "safepit.hostname="); ok && v != "" {
			return v
		}
	}
	return ""
}

// ensureHostsEntry appends "127.0.1.1 <hostname>" to /etc/hosts if that line
// is missing. Best effort: the rootfs may be read-only.
func ensureHostsEntry(log *slog.Logger, hostname string) {
	const path = "/etc/hosts"
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Warn("init: read /etc/hosts", "err", err)
		return
	}
	want := "127.0.1.1 " + hostname
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == want {
			return
		}
	}
	prefix := ""
	if len(b) > 0 && !strings.HasSuffix(string(b), "\n") {
		prefix = "\n"
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log.Warn("init: update /etc/hosts", "hostname", hostname, "err", err)
		return
	}
	defer f.Close()
	if _, err := f.WriteString(prefix + want + "\n"); err != nil {
		log.Warn("init: update /etc/hosts", "hostname", hostname, "err", err)
	}
}

// bringUpLoopback sets IFF_UP on lo. The VM has no other network interface,
// but loopback is needed for the egress forwarder and preview apps.
func bringUpLoopback() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return fmt.Errorf("SIOCGIFFLAGS: %w", err)
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	if err := unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr); err != nil {
		return fmt.Errorf("SIOCSIFFLAGS: %w", err)
	}
	return nil
}

// childArgs removes --init/--init-child (both flag and =value forms) and adds
// --init-child at the end.
func childArgs(args []string) []string {
	out := make([]string, 0, len(args)+1)
	for _, a := range args {
		switch {
		case a == "--init", a == "-init":
			continue
		case a == "--init-child", a == "-init-child":
			continue
		case strings.HasPrefix(a, "--init="), strings.HasPrefix(a, "-init="):
			continue
		case strings.HasPrefix(a, "--init-child="), strings.HasPrefix(a, "-init-child="):
			continue
		}
		out = append(out, a)
	}
	return append(out, "--init-child")
}

package guest

import "log/slog"

// TmpKeep is the one entry of /tmp in a gVisor sandbox: the directory of X's
// sockets, as systemd-tmpfiles makes it on Debian and Ubuntu. runsc puts a
// tmpfs, in the sandbox's memory, on a /tmp that is empty when the container
// starts, and has no flag against it. With this directory in it, /tmp stays on
// the root's writable layer, on the disk, in the start of a template (the
// runtime puts it in the template's /tmp) and in that of a snapshot's files
// (RunContainerInit keeps it).
const TmpKeep = ".X11-unix"

// InitConfig configures the PID 1 init companion (guest-agent --init).
type InitConfig struct {
	// Hostname is used when the kernel cmdline has no safepit.hostname=.
	Hostname string
	// Args are the agent's original arguments. --init is stripped and
	// --init-child is added before the agent is re-exec'd as a child.
	Args []string
	// Logger receives init messages (nil = slog.Default()).
	Logger *slog.Logger
}

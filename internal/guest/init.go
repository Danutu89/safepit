package guest

import "log/slog"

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

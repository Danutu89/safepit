package app

import (
	"fmt"
	"time"

	"github.com/Danutu89/safepit/internal/runtime"
)

// checkNotNegative refuses the numbers and durations of cfg below zero: most
// would turn a limit or a timer off, which is what 0 is for.
func checkNotNegative(cfg *Config) error {
	for _, v := range []struct {
		flag     string
		value    any
		negative bool
		zero     string
	}{
		{"join-token-ttl", cfg.JoinTokenTTL, cfg.JoinTokenTTL < 0, "no expiry"},
		{"max-sandboxes-per-owner", cfg.MaxSandboxesPerOwner, cfg.MaxSandboxesPerOwner < 0, "unlimited"},
		{"reaper-interval", cfg.ReaperInterval, cfg.ReaperInterval < 0, "the default, 30s"},
		{"history-retention", cfg.HistoryRetention, cfg.HistoryRetention < 0, "keep everything"},
		{"event-retention", cfg.EventRetention, cfg.EventRetention < 0, "the default, 30 days"},
		{"node-token-ttl", cfg.NodeTokenTTL, cfg.NodeTokenTTL < 0, "no rotation"},
		{"capacity", cfg.Capacity, cfg.Capacity < 0, "unlimited"},
		{"idle-timeout", cfg.IdleTimeout, cfg.IdleTimeout < 0, "never"},
		{"hibernate-after", cfg.HibernateAfter, cfg.HibernateAfter < 0, "never"},
		{"sandbox-log-size", cfg.SandboxLogMiB, cfg.SandboxLogMiB < 0, "keep no logs"},
		{"sandbox-log-retention", cfg.SandboxLogRetention, cfg.SandboxLogRetention < 0, "delete them with the sandbox"},
		{"boot-timeout", cfg.BootTimeout, cfg.BootTimeout < 0, "the default, " + runtime.DefaultBootTimeout.String()},
		{"restore-concurrency", cfg.RestoreConcurrency, cfg.RestoreConcurrency < 0, "what is safe on this machine"},
		{"ready-vms", cfg.ReadyVMs, cfg.ReadyVMs < 0, "none"},
		{"ready-vms-memory", cfg.ReadyVMsMemory, cfg.ReadyVMsMemory < 0, fmt.Sprintf("the default, %d", runtime.DefaultReadyMemoryMiB)},
	} {
		if v.negative {
			return fmt.Errorf("--%s %v: must not be negative (0 = %s)", v.flag, v.value, v.zero)
		}
	}
	if cfg.HistoryRetention > 0 && cfg.HistoryRetention < minHistoryRetention {
		return fmt.Errorf("--history-retention %v: must be at least %v: what is older is deleted for good (0 = keep everything)", cfg.HistoryRetention, minHistoryRetention)
	}
	if cfg.EventRetention > 0 && cfg.EventRetention < minHistoryRetention {
		return fmt.Errorf("--event-retention %v: must be at least %v: who follows the events may be away for a while (0 = 30 days)", cfg.EventRetention, minHistoryRetention)
	}
	return nil
}

// minHistoryRetention is there for typing errors: nothing brings the history
// back.
const minHistoryRetention = 24 * time.Hour

package app

import (
	"fmt"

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
		{"node-token-ttl", cfg.NodeTokenTTL, cfg.NodeTokenTTL < 0, "no rotation"},
		{"capacity", cfg.Capacity, cfg.Capacity < 0, "unlimited"},
		{"idle-timeout", cfg.IdleTimeout, cfg.IdleTimeout < 0, "never"},
		{"hibernate-after", cfg.HibernateAfter, cfg.HibernateAfter < 0, "never"},
		{"boot-timeout", cfg.BootTimeout, cfg.BootTimeout < 0, "the default, " + runtime.DefaultBootTimeout.String()},
		{"restore-concurrency", cfg.RestoreConcurrency, cfg.RestoreConcurrency < 0, "what is safe on this machine"},
		{"ready-vms", cfg.ReadyVMs, cfg.ReadyVMs < 0, "none"},
		{"ready-vms-memory", cfg.ReadyVMsMemory, cfg.ReadyVMsMemory < 0, fmt.Sprintf("the default, %d", runtime.DefaultReadyMemoryMiB)},
	} {
		if v.negative {
			return fmt.Errorf("--%s %v: must not be negative (0 = %s)", v.flag, v.value, v.zero)
		}
	}
	return nil
}

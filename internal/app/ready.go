package app

import (
	"errors"
	"fmt"
)

// checkReadyVMs refuses what would ask for ready VMs and not get any.
func checkReadyVMs(cfg *Config) error {
	switch {
	case cfg.ReadyVMsMemory > 0 && cfg.ReadyVMs == 0:
		return fmt.Errorf("--ready-vms-memory %d: it limits the VMs of --ready-vms, which is 0", cfg.ReadyVMsMemory)
	case cfg.ReadyVMs > 0 && cfg.NoTemplateSnapshots:
		return errors.New("--ready-vms needs the template snapshots that --no-template-snapshots turns off")
	}
	return nil
}

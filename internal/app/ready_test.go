package app

import (
	"path/filepath"
	"strings"
	"testing"
)

// Flags that contradict each other stop the start before anything is made in the
// data dir.
func TestStartRefusesReadyVMsThatCannotBe(t *testing.T) {
	for want, cfg := range map[string]Config{
		"--ready-vms-memory 512: ":                       {ReadyVMsMemory: 512},
		"--ready-vms needs the template snapshots that ": {ReadyVMs: 2, NoTemplateSnapshots: true},
	} {
		dir := t.TempDir()
		cfg.Role, cfg.DataDir, cfg.Store = "gateway", dir, "sqlite"
		a, err := Start(t.Context(), cfg)
		if err == nil {
			a.Close()
			t.Fatalf("%s started", want)
		}
		if !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q does not start with %q", err, want)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
			t.Errorf("left in the data dir: %v", left)
		}
	}
}

package doctor

import (
	"fmt"
	goruntime "runtime"

	sprt "github.com/Danutu89/safepit/internal/runtime"
)

// selectRuntime follows runtime.Open without calling it: Open is for a node,
// it locks the data directory and clears what an earlier node left there,
// which must not happen under a running server or before the next start.
func selectRuntime(pref string) (string, error) {
	firecracker := func() error { _, err := sprt.NewFirecracker(""); return err }
	gvisor := func() error { _, err := sprt.NewGVisor(""); return err }
	switch pref {
	case "firecracker":
		return pref, firecracker()
	case "gvisor":
		return pref, gvisor()
	case "local":
		return pref, nil
	case "auto":
		// Firecracker that is there but cannot use its jailer is still the
		// choice of auto: the server stops, it does not try gVisor.
		fcErr := firecracker()
		if fcErr == nil {
			return "firecracker", nil
		}
		gvErr := gvisor()
		if gvErr == nil {
			return "gvisor", nil
		}
		if goruntime.GOOS != "linux" {
			return "local", nil
		}
		return "", fmt.Errorf("%w; %w", fcErr, gvErr)
	}
	return "", fmt.Errorf("unknown runtime %q (firecracker | gvisor | local | auto)", pref)
}

//go:build !linux

package guest

import "log/slog"

// WatchMemory is only for the agent of a VM.
func WatchMemory(*slog.Logger) {}

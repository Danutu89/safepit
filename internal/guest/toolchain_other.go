//go:build !linux

package guest

// MountToolchain does nothing: only a VM has such a device.
func MountToolchain() error { return nil }

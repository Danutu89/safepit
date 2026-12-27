//go:build !linux

package guest

// LockProgram is only for the agent of a VM.
func LockProgram() error { return nil }

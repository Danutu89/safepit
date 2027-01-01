//go:build !linux

package runtime

import "time"

// killStrays: gVisor runs only on Linux, and the tests here have a fake runsc.
func killStrays(string, time.Duration) error { return nil }

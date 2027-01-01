//go:build !linux

package runtime

func canUseIOUring() bool { return false }

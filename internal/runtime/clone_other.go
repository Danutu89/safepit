//go:build !darwin && !linux

package runtime

func cloneFile(src, dst string) error { return errNoClone }

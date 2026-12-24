package runtime

import (
	"errors"
	"os"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// cloneOrCopy copies src to dst, trying a filesystem clone (APFS clonefile
// on macOS, reflink FICLONE on Linux) and falling back to a copy that keeps the holes.
func cloneOrCopy(src, dst string) error {
	_ = os.Remove(dst)
	if err := cloneFile(src, dst); err == nil {
		return nil
	}
	_ = os.Remove(dst)
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := snapshot.CopyFile(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}

var errNoClone = errors.New("runtime: filesystem clone unsupported")

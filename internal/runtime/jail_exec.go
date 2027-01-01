package runtime

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

// execDirName is where a node keeps the copy of firecracker that the jailer
// copies into each jail. It starts with a dot: no sandbox id does, so the
// sweep of leftovers leaves it alone.
const execDirName = ".vmm"

// stageExec gives the jailer a copy of Binary on the file system of the jails.
// The jailer copies its exec file into each jail when a VMM starts, and on the
// same file system that copy is a clone where the file system can make one
// (XFS with reflinks, btrfs), so no data is written. From another file system
// it writes all of the binary for every VM, behind whatever else the host has to
// write: on a busy disk that took longer than fcAPITimeout, and a fork failed
// with "API socket not ready". Without the copy the jailer copies Binary, as
// before.
//
// Each version has a directory of its own, named by its content; those of
// other versions go once this process has the sandboxes (see sweepLater).
func (f *Firecracker) stageExec() {
	if f.Jailer == "" || f.Binary == "" {
		return
	}
	dir := filepath.Join(f.DataDir, execDirName)
	exec, err := stageFile(f.Binary, dir)
	if err != nil {
		slog.Warn("the jailer copies firecracker from where it is installed: its copy on the data volume can't be made", "err", err)
		return
	}
	f.jailExec = exec
	keep := filepath.Base(filepath.Dir(exec))
	_ = f.sweepLater(func() error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		for _, e := range entries {
			if e.Name() != keep {
				if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
					slog.Warn("a copy of firecracker of another version can't be removed", "dir", filepath.Join(dir, e.Name()), "err", err)
				}
			}
		}
		return nil
	})
}

// execFile is the file that the jailer copies into a jail.
func (f *Firecracker) execFile() string {
	if f.jailExec != "" {
		return f.jailExec
	}
	return f.Binary
}

// stageFile puts a copy of src under dir/<its sha256>/<its name>, once, and
// returns its path. One that is there with other content is made again.
func stageFile(src, dir string) (string, error) {
	b, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	name := hex.EncodeToString(sum[:8])
	dst := filepath.Join(dir, name, filepath.Base(src))
	if have, err := os.ReadFile(dst); err == nil && bytes.Equal(have, b) {
		return dst, nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Chmod(0o755)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	if err != nil {
		return "", fmt.Errorf("copy %s to %s: %w", src, dst, err)
	}
	return dst, syncDir(filepath.Dir(dst))
}

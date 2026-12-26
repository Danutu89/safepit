//go:build unix

package guest

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// A template keeps its sandboxes from being paused while a service of its own
// runs, one that only calls out and so never looks active from the host. Each
// file in /etc/safepit/keep-awake.d holds the path of a pid file; while that
// process lives it counts as a background process.

// keepAwakeFiles reads the paths of the pid files. The agent does it once, at
// boot: only a template exempts its sandboxes from the idle limits of a key,
// not what runs in them later.
func keepAwakeFiles(root string) []string {
	dir := filepath.Join(root, "etc", "safepit", "keep-awake.d")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if b, err := readSmall(filepath.Join(dir, e.Name())); err == nil && filepath.IsAbs(string(b)) {
			out = append(out, string(b))
		}
	}
	return out
}

// keptAwake is how many of those services run.
func (s *Server) keptAwake() int {
	n := 0
	for _, path := range s.keepAwake {
		b, err := readSmall(path)
		if err != nil {
			continue
		}
		pid, err := strconv.Atoi(string(b))
		if err != nil || pid <= 1 {
			continue
		}
		if err := syscall.Kill(pid, 0); err == nil || errors.Is(err, syscall.EPERM) {
			n++
		}
	}
	return n
}

// readSmall returns what a small regular file holds, trimmed. The pid file is
// in the hands of the sandbox's user: a pipe there must not block the agent.
func readSmall(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	return bytes.TrimSpace(b), err
}

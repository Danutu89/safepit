//go:build unix

package guest

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// behindLink is the file that a write to p changes: what p leads to if it is a
// symbolic link, which otherwise a plain file would replace. A link that leads
// out of the root isn't followed.
func (s *Server) behindLink(p string) string {
	if st, err := os.Lstat(p); err != nil || st.Mode()&os.ModeSymlink == 0 {
		return p
	}
	target, err := filepath.EvalSymlinks(p)
	if err != nil {
		return p
	}
	root, err := filepath.EvalSymlinks(s.cfg.Root)
	if err != nil {
		return p
	}
	if rel, err := filepath.Rel(root, target); err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return p
	}
	return target
}

// keepOwner gives the file at path the owner and the group of old, which it
// takes the place of. Without the right to do that it keeps its own.
func keepOwner(path string, old os.FileInfo) {
	if st, ok := old.Sys().(*syscall.Stat_t); ok {
		if os.Lchown(path, int(st.Uid), int(st.Gid)) != nil {
			_ = os.Lchown(path, -1, int(st.Gid))
		}
	}
}

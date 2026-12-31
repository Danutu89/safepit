package runtime

import (
	"os"
	"path/filepath"
)

// CanClone reports whether files in dir can be cloned (reflink), by doing it. A
// sandbox's copy of its template costs nothing then.
func CanClone(dir string) (bool, error) {
	tmp, err := os.MkdirTemp(dir, ".clone-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmp)
	src := filepath.Join(tmp, "a")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		return false, err
	}
	return cloneFile(src, filepath.Join(tmp, "b")) == nil, nil
}

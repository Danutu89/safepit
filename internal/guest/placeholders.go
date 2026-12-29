package guest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"slices"

	"github.com/Danutu89/safepit/internal/proto"
)

// maxHomeFile bounds a file that placeholders are merged into.
const maxHomeFile = 1 << 20

// handlePlaceholders writes the files that programs look for their login in.
// They say nothing that the sandbox may not know.
func (s *Server) handlePlaceholders(w http.ResponseWriter, r *http.Request) {
	var req proto.PlaceholdersRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	for _, f := range req.Files {
		if !filepath.IsLocal(f.Path) || f.Path == "." {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("%q is not a path under a home directory", f.Path))
			return
		}
	}
	homes, err := s.homes()
	for _, home := range homes {
		for _, f := range req.Files {
			if e := placeFile(home, f); e != nil {
				err = errors.Join(err, fmt.Errorf("%s in %s: %w", f.Path, home, e))
			}
		}
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// homes are the home directories of those who run agents here: root, dev, and
// whoever the commands have for HOME.
func (s *Server) homes() ([]string, error) {
	own, err := s.authHome()
	if err != nil {
		return nil, err
	}
	out := []string{own}
	if !s.cfg.SystemTrust {
		return out, nil
	}
	for _, name := range []string{"root", proto.DesktopUser} {
		u, err := user.Lookup(name)
		if err != nil || !filepath.IsAbs(u.HomeDir) || u.HomeDir == "/" || slices.Contains(out, filepath.Clean(u.HomeDir)) {
			continue
		}
		if st, err := os.Stat(u.HomeDir); err == nil && st.IsDir() {
			out = append(out, filepath.Clean(u.HomeDir))
		}
	}
	return out, nil
}

// placeFile writes f under home, as a file of home's owner. Links can lead
// nowhere outside home: whoever lives there could have put them.
func placeFile(home string, f proto.PlaceholderFile) error {
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	st, err := root.Stat(".")
	if err != nil {
		return err
	}
	own := func(f *os.File) error { return giveTo(f, st) }

	name := filepath.ToSlash(filepath.Clean(f.Path))
	var dirs []string
	for d := path.Dir(name); d != "."; d = path.Dir(d) {
		dirs = append(dirs, d)
	}
	for _, d := range slices.Backward(dirs) {
		err := root.Mkdir(d, 0o700)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		dir, err := root.Open(d)
		if err != nil {
			return err
		}
		err = own(dir)
		dir.Close()
		if err != nil {
			return err
		}
	}

	data := []byte(f.Data)
	switch old, err := root.Lstat(name); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case !old.Mode().IsRegular():
		if err := root.Remove(name); err != nil {
			return err
		}
	default:
		had, err := readHomeFile(root, name)
		if err != nil {
			return err
		}
		if f.Merge {
			data = merged(had, data)
		}
		if bytes.Equal(had, data) && old.Mode().Perm() == 0o600 {
			return nil
		}
	}
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	return errors.Join(err, out.Chmod(0o600), own(out), out.Close())
}

// readHomeFile returns nothing for a file that is too big to be a login.
func readHomeFile(root *os.Root, name string) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxHomeFile+1))
	if len(b) > maxHomeFile {
		b = nil
	}
	return b, err
}

// merged sets the keys of the JSON object set in the one that is in old, and
// returns set when old has none. It returns old, byte for byte, when there is
// nothing to change.
func merged(old, set []byte) []byte {
	var have, want map[string]json.RawMessage
	if json.Unmarshal(old, &have) != nil || have == nil || json.Unmarshal(set, &want) != nil {
		return set
	}
	changed := false
	for k, v := range want {
		if !sameJSON(have[k], v) {
			have[k], changed = v, true
		}
	}
	if !changed {
		return old
	}
	out, err := json.MarshalIndent(have, "", "  ")
	if err != nil {
		return set
	}
	return append(out, '\n')
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y bytes.Buffer
	return len(a) > 0 && json.Compact(&x, a) == nil && json.Compact(&y, b) == nil && bytes.Equal(x.Bytes(), y.Bytes())
}

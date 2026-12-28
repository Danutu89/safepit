//go:build unix

package guest

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Writing over a file changes its content and nothing else about it.
func TestOverwriteKeepsTheFile(t *testing.T) {
	s, c := newTestGuest(t)
	path := func(name string) string { return filepath.Join(s.cfg.Workdir, name) }
	if err := os.WriteFile(path("real"), []byte("old"), 0o640); err != nil {
		t.Fatal(err)
	}
	gid := -1 // another of the test's own groups: only root can give files away
	groups, _ := os.Getgroups()
	st, err := os.Stat(path("real"))
	if err != nil {
		t.Fatal(err)
	}
	was := int(st.Sys().(*syscall.Stat_t).Gid)
	for _, g := range groups {
		if g != was && os.Chown(path("real"), -1, g) == nil {
			gid = g
			break
		}
	}
	for link, to := range map[string]string{"near": "real", "far": "near"} {
		if err := os.Symlink(to, path(link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"real", "near", "far"} {
		if err := c.WriteFile(t.Context(), name, []byte("by "+name)); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(path("real")); err != nil || string(b) != "by "+name {
			t.Errorf("through %s: %q, %v", name, b, err)
		}
		st, err := os.Lstat(path("real"))
		if err != nil {
			t.Fatal(err)
		}
		if got := int(st.Sys().(*syscall.Stat_t).Gid); st.Mode() != 0o640 || gid >= 0 && got != gid {
			t.Errorf("through %s: mode %v, group %d, want %d", name, st.Mode(), got, gid)
		}
	}
	for _, link := range []string{"near", "far"} {
		if st, err := os.Lstat(path(link)); err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s isn't a link any more: %v, %v", link, st, err)
		}
	}

	// On the local runtime the root is a directory of the host: a link that
	// leads out of it is replaced, not followed.
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path("out")); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteFile(t.Context(), "out", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(outside); string(b) != "mine" {
		t.Errorf("a write left the root: %q", b)
	}
	if b, _ := os.ReadFile(path("out")); string(b) != "x" {
		t.Errorf("the link: %q", b)
	}
}

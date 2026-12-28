package runtime

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Templates names the templates that this node has a disk image of.
func (f *Firecracker) Templates() ([]string, error) {
	return installedTemplates(f.TemplatesDir, "rootfs.ext4", fs.FileMode.IsRegular)
}

// Templates names the templates that this node has a root directory of.
func (g *GVisor) Templates() ([]string, error) {
	return installedTemplates(g.TemplatesDir, "rootfs", fs.FileMode.IsDir)
}

// installedTemplates are the directories in dir that have a root of that kind,
// by name. It is never nil: no template is an answer too.
func installedTemplates(dir, root string, is func(fs.FileMode) bool) ([]string, error) {
	names := []string{}
	if dir == "" {
		return names, nil
	}
	list, err := os.ReadDir(dir) // sorted
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range list {
		// Not e.IsDir: a template, or its root, can be a link.
		if st, err := os.Stat(filepath.Join(dir, e.Name(), root)); err == nil && is(st.Mode()) {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

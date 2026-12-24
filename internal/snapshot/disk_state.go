package snapshot

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Syncer is implemented by stores whose Put can still be undone by a crash of
// the machine: after Sync the blobs under keys stay.
type Syncer interface {
	Sync(ctx context.Context, keys []string) error
}

// TreeStore is implemented by stores that keep blobs in directories, where a
// crash can leave halves of blobs that List does not show.
type TreeStore interface {
	// Subtrees names what is directly under the directory of prefix.
	Subtrees(prefix string) ([]string, error)
	// RemoveTree deletes everything under the directory of prefix. Nothing
	// may be writing there.
	RemoveTree(prefix string) error
}

var (
	_ Syncer    = (*Disk)(nil)
	_ TreeStore = (*Disk)(nil)
)

// Sync implements Syncer.
func (d *Disk) Sync(ctx context.Context, keys []string) error {
	dirs := map[string]bool{filepath.Clean(d.Dir): true}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		p, err := d.path(key)
		if err != nil {
			return err
		}
		if err := syncPath(p); err != nil {
			return err
		}
		for dir := filepath.Dir(p); !dirs[dir]; dir = filepath.Dir(dir) {
			dirs[dir] = true
		}
	}
	for dir := range dirs {
		if err := syncPath(dir); err != nil {
			return err
		}
	}
	return nil
}

func syncPath(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// Subtrees implements TreeStore.
func (d *Disk) Subtrees(prefix string) ([]string, error) {
	p, err := d.path(prefix)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// RemoveTree implements TreeStore.
func (d *Disk) RemoveTree(prefix string) error {
	p, err := d.path(prefix)
	if err != nil {
		return err
	}
	return os.RemoveAll(p)
}

package snapshot

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

// Sweep implements Sweeper. It reads every block list of the space of prefix
// and deletes the blocks and packs none of them names. A list it can't read stops it
// before anything is deleted. Uploads to the space by this process wait for
// it; the space of a sandbox is written by the node that has the sandbox.
func (s *S3) Sweep(ctx context.Context, prefix string) error {
	space := spaceOf(prefix)
	if space == "" || strings.HasPrefix(space, "bases/") {
		return nil
	}
	release := s.useSpace(space, true)
	defer release()
	infos, err := s.List(ctx, space)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	named := map[string]bool{} // keys of the blocks and packs the lists name
	var blocks []string
	for _, in := range infos {
		if strings.HasPrefix(in.Key, space+"blocks/") {
			if h, z, ok := blockName(path.Base(in.Key)); ok && in.Key == blockKey(space, h, z) {
				blocks = append(blocks, in.Key)
			}
			continue
		}
		if packName(space, in.Key) {
			blocks = append(blocks, in.Key)
			continue
		}
		if !isBlocksKey(in.Key) {
			continue
		}
		idx, _, err := s.readIndex(ctx, in.Key)
		if errors.Is(err, ErrNotFound) {
			continue // deleted since the listing: it names nothing
		}
		if err != nil {
			return fmt.Errorf("snapshot/s3: sweep %s: %w", space, err)
		}
		for _, e := range idx.Blocks {
			if e.P > 0 {
				named[packKey(space, idx.Packs[e.P-1])] = true
			} else if !e.Base {
				named[blockKey(space, e.Hash, e.Z)] = true
			}
		}
	}
	unnamed := slices.DeleteFunc(blocks, func(k string) bool { return named[k] })
	failed := s.DeleteAll(ctx, unnamed)
	for _, k := range unnamed {
		if err := failed[k]; err != nil {
			return err
		}
	}
	return nil
}

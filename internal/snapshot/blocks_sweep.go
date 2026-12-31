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
		names, err := s.readNames(ctx, in.Key)
		if errors.Is(err, ErrNotFound) {
			continue // deleted since the listing: it names nothing
		}
		if err != nil {
			return fmt.Errorf("snapshot/s3: sweep %s: %w", space, err)
		}
		for _, id := range names.packs {
			named[packKey(space, id)] = true
		}
		for _, k := range names.blocks {
			named[space+"blocks/"+k] = true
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

// namesOf is what a list depends on, for who only cleans up. That needs no key.
type namesOf struct {
	base   string
	packs  []string
	blocks []string // the names of those that are objects of their own
}

func (s *S3) readNames(ctx context.Context, key string) (n namesOf, err error) {
	b, _, err := s.getSmall(ctx, key, maxBlockIndex)
	if err != nil {
		return n, err
	}
	names, _, _, sealed, err := parseListNames(b)
	if err != nil {
		return n, fmt.Errorf("snapshot/s3: %s: %w", key, err)
	}
	if sealed {
		return namesOf{base: names.Base, packs: names.Packs}, nil
	}
	idx, err := parseIndex(b, false)
	if err != nil {
		return n, fmt.Errorf("snapshot/s3: %s: %w", key, err)
	}
	n.base = idx.Base
	used := make([]bool, len(idx.Packs))
	for _, e := range idx.Blocks {
		if e.P > 0 {
			used[e.P-1] = true
		} else if !e.Base {
			n.blocks = append(n.blocks, path.Base(blockKey("", e.Hash, e.Z)))
		}
	}
	for i, id := range idx.Packs {
		if used[i] {
			n.packs = append(n.packs, id)
		}
	}
	return n, nil
}

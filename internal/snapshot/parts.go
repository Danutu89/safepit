package snapshot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

// FormatBlocks is the manifest format whose Blocks name parts kept as lists of
// blocks. Manifests without a format (0) have only whole blobs in Parts.
const FormatBlocks = 2

// FormatPacks is FormatBlocks with lists that may name packs of blocks
// (packs.go), which a node of before can't read.
const FormatPacks = 3

// BlocksSuffix ends the key of a block list. Get and LocalPath of such a key
// return the file it describes, not the list.
const BlocksSuffix = ".blocks"

// BlockOptions tunes how a file is stored as blocks.
type BlockOptions struct {
	// Base is a local file the blob started as, the root disk image of the
	// sandbox's template. Blocks the image also has are not sent with the
	// sandbox: the image is stored once, under its content, for every
	// sandbox made from it.
	Base string
}

// BlockStats says what storing a file cost.
type BlockStats struct {
	// Size is the file's size, Sent the bytes uploaded for it, BaseSent those
	// of them that stored the template's image the first time.
	Size, Sent, BaseSent int64
	// Blocks is how many the file has; each was zeros (or a hole), in the
	// image, already in the sandbox's space (kept), or sent.
	Blocks, ZeroBlocks, BaseBlocks, KeptBlocks, SentBlocks int
	// Packed: the list is one that only a reader of FormatPacks understands.
	Packed bool
	// List is the SHA-256 of the list as it was sent.
	List string
}

// BlockPutter is implemented by stores that keep big files as blocks (S3).
// Only the blocks that the sandbox's space and the template's image do not
// have yet are sent.
type BlockPutter interface {
	// PutBlocks stores f under key, which ends in BlocksSuffix.
	PutBlocks(ctx context.Context, key string, f *os.File, opt BlockOptions) (BlockStats, error)
}

// Sweeper is implemented by stores with blocks: Sweep deletes the blocks of
// the sandbox space of prefix that no block list there names any more.
type Sweeper interface {
	Sweep(ctx context.Context, prefix string) error
}

// BaseHinter is implemented by stores with blocks: a restore names the local
// image its template has now, and blocks of the image are read from it when
// they are the same, checked one by one.
type BaseHinter interface {
	HintBase(path string)
}

// PagedOpener is implemented by stores that can read a file kept as blocks in
// any order: straight to where it is wanted, or while a guest already uses it.
type PagedOpener interface {
	// OpenPaged opens the block list under key, or returns ErrNotPaged for a
	// blob that is not one.
	OpenPaged(ctx context.Context, key string) (*Paged, error)
	// LazyMemory says that the operator lets guests run before all of their
	// memory is there.
	LazyMemory() bool
}

// ErrNotPaged is the answer about a blob that is only read whole.
var ErrNotPaged = errors.New("snapshot: this blob is only read whole")

// HintBase tells s, when it cares, which local image a restore may read.
func HintBase(s SnapshotStore, path string) {
	if h, ok := s.(BaseHinter); ok && path != "" {
		h.HintBase(path)
	}
}

// PutFile stores f as the part name of the snapshot under prefix and records
// it in m: as blocks when the store keeps them and the file is big enough
// (Blocks, FormatBlocks or FormatPacks), else as a whole blob (Parts).
func PutFile(ctx context.Context, s SnapshotStore, m *Manifest, prefix, name string, f *os.File, opt BlockOptions) (BlockStats, error) {
	st, err := f.Stat()
	if err != nil {
		return BlockStats{}, err
	}
	if bp, ok := s.(BlockPutter); ok && st.Size() >= minBlockFile {
		key := prefix + name + BlocksSuffix
		stats, err := bp.PutBlocks(ctx, key, f, opt)
		if err != nil {
			return stats, err
		}
		if m.Blocks == nil {
			m.Blocks = map[string]string{}
		}
		m.Blocks[name] = key
		delete(m.Parts, name)
		if m.Format = max(m.Format, FormatBlocks); stats.Packed {
			m.Format = FormatPacks
		}
		return stats, nil
	}
	key := prefix + name
	n, err := s.Put(ctx, key, f)
	if err != nil {
		return BlockStats{}, err
	}
	if m.Parts == nil {
		m.Parts = map[string]string{}
	}
	m.Parts[name] = key
	delete(m.Blocks, name)
	return BlockStats{Size: n, Sent: n}, nil
}

// minBlockFile is the size from which a file goes as blocks: smaller ones
// (vmstate) are one request either way.
const minBlockFile = 1 << 20

// Part returns the key of a part, a whole blob or a block list. Get and
// LocalPath read either as the file.
func (m *Manifest) Part(name string) string {
	if k := m.Parts[name]; k != "" {
		return k
	}
	return m.Blocks[name]
}

// Keys returns the keys of every part, sorted.
func (m *Manifest) Keys() []string {
	keys := make([]string, 0, len(m.Parts)+len(m.Blocks))
	for _, k := range m.Parts {
		keys = append(keys, k)
	}
	for _, k := range m.Blocks {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// checkFormat validates what a manifest of the block format adds.
func (m *Manifest) checkFormat(prefix string) error {
	if m.Format > FormatSealed {
		return fmt.Errorf("snapshot: %smanifest.json has format %d, from a newer version (this node reads up to %d)", prefix, m.Format, FormatSealed)
	}
	lists := m.Format == FormatBlocks || m.Format == FormatPacks
	if m.Format < 0 || m.Format != FormatSealed && lists != (len(m.Blocks) > 0) {
		return fmt.Errorf("snapshot: %smanifest.json: format %d does not match its parts", prefix, m.Format)
	}
	for name, key := range m.Blocks {
		if _, dup := m.Parts[name]; dup {
			return fmt.Errorf("snapshot: %smanifest.json: part %q is listed twice", prefix, name)
		}
		if clean, err := cleanObjectKey(key); err != nil || clean != key || !strings.HasPrefix(key, prefix) || !strings.HasSuffix(key, BlocksSuffix) {
			return fmt.Errorf("snapshot: %smanifest.json: part %q is outside the snapshot", prefix, name)
		}
	}
	return nil
}

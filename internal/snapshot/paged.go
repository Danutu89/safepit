package snapshot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

// pagedPatience is how long a download for memory that a guest already runs on
// is tried again (Persist): when it fails for good, the sandbox is lost.
const pagedPatience = 2 * time.Minute

// Paged is a file kept as blocks that is read in the order its user needs.
type Paged struct {
	r  *blockReader
	at map[int64]int // the place of a block in the list
}

// OpenPaged implements PagedOpener.
func (s *S3) OpenPaged(ctx context.Context, key string) (*Paged, error) {
	if !isBlocksKey(key) {
		return nil, ErrNotPaged
	}
	return s.openPaged(ctx, key, nil)
}

func (s *S3) openPaged(ctx context.Context, key string, sl *seals) (*Paged, error) {
	idx, _, err := s.readIndex(ctx, key, sl)
	if err != nil {
		return nil, err
	}
	r, err := s.newBlockReader(key, idx, sl)
	if err != nil {
		return nil, err
	}
	f := &Paged{r: r, at: make(map[int64]int, len(idx.Blocks))}
	for i, e := range idx.Blocks {
		f.at[e.I] = i
	}
	return f, nil
}

// LazyMemory implements PagedOpener.
func (s *S3) LazyMemory() bool { return !s.Config.NoLazyMemory }

// CopyTo makes w, a new empty file, the file.
func (f *Paged) CopyTo(ctx context.Context, w *os.File) error { return f.r.copyTo(ctx, w) }

// Persist has reads that fail tried again for minutes instead of a few times:
// somebody already depends on them.
func (f *Paged) Persist() { f.r.patience = pagedPatience }

// Size is the size of the file, BlockSize that of its blocks; the last one may
// be shorter.
func (f *Paged) Size() int64      { return f.r.idx.Size }
func (f *Paged) BlockSize() int64 { return f.r.idx.BlockSize }

// Blocks lists the blocks that have data, in order. The others are zeros.
func (f *Paged) Blocks() []int64 {
	out := make([]int64, len(f.r.idx.Blocks))
	for i, e := range f.r.idx.Blocks {
		out[i] = e.I
	}
	return out
}

// Read fetches one block that somebody waits for, before what ReadAll still has
// to fetch, and hands it to put, whose p is only valid until it returns.
func (f *Paged) Read(ctx context.Context, i int64, put func(p []byte) error) error {
	at, ok := f.at[i]
	if !ok {
		return fmt.Errorf("snapshot: block %d has no data", i)
	}
	leave, err := f.r.user.enter(ctx, true)
	if err != nil {
		return err
	}
	defer leave()
	b := f.r.s.buffer(f.r.idx.BlockSize)
	defer f.r.s.putBuffer(b)
	return f.r.run(ctx, fetchJob{f.r.idx.Blocks[at]}, b, func(_ blockEntry, p []byte) error { return put(p) })
}

// ReadAll fetches every block that has data and that have does not know, those
// of first before the others, and hands each to put, several at a time.
func (f *Paged) ReadAll(ctx context.Context, first []int64, have func(i int64) bool, put func(i int64, p []byte) error) error {
	early := make(map[int64]bool, len(first))
	var hot, rest []blockEntry
	for _, i := range first {
		if at, ok := f.at[i]; ok && !early[i] {
			early[i] = true
			hot = append(hot, f.r.idx.Blocks[at])
		}
	}
	for _, e := range f.r.idx.Blocks {
		if !early[e.I] {
			rest = append(rest, e)
		}
	}
	jobs := append(f.r.jobs(hot), f.r.jobs(rest)...)
	return f.r.fetch(ctx, jobs, func(job fetchJob) fetchJob {
		// Only the ends are cut: one download goes over what is in between.
		for len(job) > 0 && have(job[0].I) {
			job = job[1:]
		}
		for len(job) > 0 && have(job[len(job)-1].I) {
			job = job[:len(job)-1]
		}
		return job
	}, func(e blockEntry, p []byte) error { return put(e.I, p) })
}

// Close gives back what the reader has open.
func (f *Paged) Close() { f.r.close() }

// Hot blocks: which blocks of its memory a sandbox needed first when it last
// woke, in that order. They are fetched first the next time, on whatever node.
// It is only advice, so everything about it may fail.

const (
	hotName   = "mem.hot"
	maxHot    = 4096
	maxHotLen = 256 << 10
)

type hotBlocks struct {
	Format    int     `json:"format"`
	BlockSize int64   `json:"block_size"`
	Blocks    []int64 `json:"blocks"`
}

// HotBlocks reads the hot blocks of the sandbox whose memory is under key, and
// how big these blocks are; none when there are no good ones.
func HotBlocks(ctx context.Context, s SnapshotStore, key string) (blocks []int64, blockSize int64) {
	space := spaceOf(key)
	if !strings.HasPrefix(space, "sandboxes/") {
		return nil, 0
	}
	rc, err := s.Get(ctx, space+hotName)
	if err != nil {
		return nil, 0
	}
	defer rc.Close()
	var h hotBlocks
	b, err := io.ReadAll(io.LimitReader(rc, maxHotLen+1))
	if err != nil || len(b) > maxHotLen || json.Unmarshal(b, &h) != nil || h.Format != 1 || len(h.Blocks) > maxHot {
		return nil, 0
	}
	return h.Blocks, h.BlockSize
}

// PutHotBlocks stores the hot blocks of the sandbox whose memory is under key:
// needed, those that its guest waited for this time, then the earlier ones. What
// was fetched ahead leaves no trace of its use, so earlier ones only go when
// there are more than limit.
func PutHotBlocks(ctx context.Context, s SnapshotStore, key string, blockSize int64, needed, earlier []int64, limit int) error {
	space := spaceOf(key)
	if !strings.HasPrefix(space, "sandboxes/") {
		return nil
	}
	if v, ok := s.(*Sealed); ok && v.under(space+hotName) != nil {
		return nil // it came with a key for the way, and nothing is known of it later
	}
	var all []int64
	seen := map[int64]bool{}
	for _, i := range slices.Concat(needed, earlier) {
		if !seen[i] && len(all) < min(limit, maxHot) {
			seen[i] = true
			all = append(all, i)
		}
	}
	if len(needed) == 0 && len(all) == len(earlier) {
		return nil // as it is stored
	}
	b, err := json.Marshal(hotBlocks{Format: 1, BlockSize: blockSize, Blocks: all})
	if err != nil {
		return err
	}
	_, err = s.Put(ctx, space+hotName, bytesReader(b))
	return err
}

var _ PagedOpener = (*S3)(nil)

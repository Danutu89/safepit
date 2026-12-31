package snapshot

import (
	"bytes"
	"cmp"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

// PutBlocks implements BlockPutter. Parallel blocks are hashed and deflated at a
// time, with 2×Parallel of them in memory, and half as many packs go up. The
// list is written last, so a list never names a block that is not there; what an
// upload that stopped half way left behind goes with the next sweep of the space.
func (s *S3) PutBlocks(ctx context.Context, key string, f *os.File, opt BlockOptions) (BlockStats, error) {
	return s.putBlocksOf(ctx, key, f, opt, nil)
}

func (s *S3) putBlocksOf(ctx context.Context, key string, f *os.File, opt BlockOptions, sl *seals) (BlockStats, error) {
	stats, err := s.putBlocks(ctx, key, f, opt, sl)
	if errors.Is(err, errBaseGone) && ctx.Err() == nil {
		// The blocks go with the sandbox, as if there were no image.
		sent := stats.Sent
		stats, err = s.putBlocks(ctx, key, f, BlockOptions{}, sl)
		stats.Sent += sent
	}
	return stats, err
}

func (s *S3) putBlocks(ctx context.Context, key string, f *os.File, opt BlockOptions, sl *seals) (BlockStats, error) {
	if clean, err := cleanObjectKey(key); err != nil || clean != key || !isBlocksKey(key) {
		return BlockStats{}, fmt.Errorf("snapshot/s3: bad block list key %q", key)
	}
	space := spaceOf(key)
	if space == "" || strings.HasPrefix(space, "bases/") {
		return BlockStats{}, fmt.Errorf("snapshot/s3: %q has no sandbox space", key)
	}
	fi, err := f.Stat()
	if err != nil {
		return BlockStats{}, err
	}
	bs := s.blockSize()
	size := fi.Size()
	stats := BlockStats{Size: size, Blocks: int((size + bs - 1) / bs)}

	var base *storedBase
	if opt.Base != "" {
		b, sent, err := s.ensureBase(ctx, opt.Base)
		stats.BaseSent, stats.Sent = sent, sent
		switch {
		case err == nil:
			base = b
		case errors.Is(err, errLocalBase) && ctx.Err() == nil:
			// The image can't be read here (gone, changing): the blocks
			// go with the sandbox, as if there were none.
		default:
			return stats, err
		}
	}

	release := s.useSpace(space, false)
	defer release()
	have, err := s.readSpace(ctx, space, sl)
	if err != nil {
		return stats, err
	}
	var packs *packWriter
	if s.packSize() > 0 {
		packs = s.newPackWriter(space)
	} else if sl != nil {
		// The name of a block that is an object of its own is its hash.
		packs = s.newPackWriter(space)
		packs.size = DefaultPackSize
	}

	var (
		mu      sync.Mutex
		entries []blockEntry
		packed  = map[string]blockEntry{} // by hash, those in packs of this call
	)
	// find looks for a block that need not be sent. Caller holds mu.
	find := func(e *blockEntry) bool {
		if base != nil && base.stored(e.Hash) {
			e.Base, e.Z = true, base.has[e.Hash]
			stats.BaseBlocks++
			return true
		}
		if b, ok := packed[e.Hash]; ok {
			e.Z, e.P, e.O, e.N = b.Z, b.P, b.O, b.N
		} else if b, ok := have[e.Hash]; !ok || b.pack != "" && packs == nil {
			return false
		} else if e.Z = b.z; b.pack != "" {
			e.P, e.O, e.N = packs.keep(b.pack), b.off, b.n
		}
		stats.KeptBlocks++
		return true
	}
	err = scanBlocks(ctx, f, size, bs, s.parallel(), func(i int64, p []byte) error {
		if allZero(p) {
			return nil
		}
		e := blockEntry{I: i, Hash: blockHash(p)}
		mu.Lock()
		found := find(&e)
		if found {
			entries = append(entries, e)
		}
		mu.Unlock()
		if found {
			return nil
		}
		var n int
		if packs != nil {
			d := deflaters.Get().(*deflater)
			defer deflaters.Put(d)
			frame, z := d.frame(p)
			if sl != nil {
				d.sealed = sl.sealFrame(d.sealed[:0], e.Hash, frame)
				frame = d.sealed
			}
			var err error
			if e.P, e.O, e.N, err = packs.add(ctx, frame); err != nil {
				return err
			}
			e.Z = z
		} else {
			var err error
			if e.Z, n, err = s.putBlock(ctx, space, e.Hash, p); err != nil {
				return err
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if packs != nil {
			packed[e.Hash] = e
		} else if b, dup := have[e.Hash]; dup && b.pack == "" {
			e.Z = b.z // another worker sent the same bytes meanwhile
		} else {
			have[e.Hash] = storedBlock{z: e.Z}
		}
		stats.SentBlocks++
		stats.Sent += int64(n)
		entries = append(entries, e)
		return nil
	})
	if packs != nil {
		perr := packs.close(ctx, err != nil)
		if err == nil {
			err = perr
		}
		stats.Sent += packs.sent
		stats.Packed = true
	}
	if err != nil {
		return stats, fmt.Errorf("snapshot/s3: blocks of %s: %w", key, err)
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].I < entries[b].I })
	idx := &blockIndex{Format: blockIndexFormat, Size: size, BlockSize: bs, Blocks: entries}
	if packs != nil {
		idx.Format, idx.Packs = packIndexFormat, packs.ids
	}
	if stats.BaseBlocks > 0 {
		idx.Base = base.img.id
		// The blocks may have taken hours to send.
		if err := s.keepBase(ctx, base); err != nil {
			return stats, err
		}
	}
	var b []byte
	if sl != nil {
		b, err = sl.encodeList(key, idx)
	} else {
		b, err = idx.encode()
	}
	if err != nil {
		return stats, err
	}
	if _, err := s.Put(ctx, key, bytes.NewReader(b)); err != nil {
		return stats, err
	}
	stats.Sent += int64(len(b))
	stats.List = blockHash(b)
	stats.ZeroBlocks = stats.Blocks - len(entries)
	return stats, nil
}

// putBlock stores one block of space, deflated when that saves an eighth.
// It returns whether it deflated and the bytes it sent.
func (s *S3) putBlock(ctx context.Context, space, hash string, p []byte) (z bool, sent int, err error) {
	body := p
	zb := deflaters.Get().(*deflater)
	defer deflaters.Put(zb)
	if c := zb.deflate(p); len(c) <= len(p)-len(p)/8 {
		body, z = c, true
	}
	if err := s.putChecked(ctx, blockKey(space, hash, z), body); err != nil {
		return false, 0, err
	}
	return z, len(body), nil
}

type deflater struct {
	buf bytes.Buffer
	w   *flate.Writer
	raw []byte // see frame

	sealed []byte
}

var deflaters = sync.Pool{New: func() any {
	d := &deflater{}
	d.w, _ = flate.NewWriter(&d.buf, flate.BestSpeed)
	return d
}}

// deflate returns p deflated, valid until the next call.
func (d *deflater) deflate(p []byte) []byte {
	d.buf.Reset()
	d.w.Reset(&d.buf)
	d.w.Write(p)
	d.w.Close()
	return d.buf.Bytes()
}

func kept(have map[string]bool, hash string) bool {
	_, ok := have[hash]
	return ok
}

// listHashes returns the blocks stored under prefix: present when stored,
// true when deflated.
func (s *S3) listHashes(ctx context.Context, prefix string) (map[string]bool, error) {
	infos, err := s.List(ctx, prefix)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	have := make(map[string]bool, len(infos))
	for _, in := range infos {
		if h, z, ok := blockName(path.Base(in.Key)); ok && in.Key == prefix+path.Base(in.Key) {
			have[h] = have[h] || z
		}
	}
	return have, nil
}

// scanBlocks reads the blocks of f that hold data (holes are skipped) and
// calls fn for each from workers goroutines, with a buffer that is fn's until
// it returns. The first error stops it.
func scanBlocks(ctx context.Context, f *os.File, size, bs int64, workers int, fn func(i int64, p []byte) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	type job struct {
		i   int64
		buf []byte
		n   int64
	}
	free := make(chan []byte, 2*workers)
	for range 2 * workers {
		free <- make([]byte, bs)
	}
	jobs := make(chan job)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if ctx.Err() == nil {
					if err := fn(j.i, j.buf[:j.n]); err != nil {
						cancel(err)
					}
				}
				free <- j.buf
			}
		}()
	}
	var rerr error
read:
	for off := int64(0); off < size; {
		start, end := nextData(f, off, size)
		if start >= size {
			break
		}
		i := start / bs
		for ; i*bs < end; i++ {
			var buf []byte
			select {
			case buf = <-free:
			case <-ctx.Done():
				break read
			}
			n := min(bs, size-i*bs)
			if got, err := f.ReadAt(buf[:n], i*bs); int64(got) < n {
				free <- buf
				rerr = cmp.Or(err, io.ErrUnexpectedEOF)
				break read
			}
			select {
			case jobs <- job{i: i, buf: buf, n: n}:
			case <-ctx.Done():
				free <- buf
				break read
			}
		}
		off = i * bs
	}
	close(jobs)
	wg.Wait()
	if rerr != nil {
		return rerr
	}
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return ctx.Err()
}

func allZero(p []byte) bool {
	for len(p) > 0 {
		n := min(len(p), copyPage)
		if !isZero(p[:n]) {
			return false
		}
		p = p[n:]
	}
	return true
}

// errLocalBase marks a template image that can't be read on this node.
var errLocalBase = errors.New("snapshot: template image")

// baseImage is a template's root disk image as blocks.
type baseImage struct {
	id  string
	idx *blockIndex // as read here, without encodings

	mu sync.Mutex
	// has is filled once the image is known to be stored: its blocks, true
	// when stored deflated. A filled map does not change.
	has map[string]bool
	// used is when this process last marked the image as used (markBase).
	used time.Time
}

// storedBase is an image that was in the store when ensureBase returned it.
type storedBase struct {
	img *baseImage
	has map[string]bool
}

func (b *storedBase) stored(hash string) bool {
	_, ok := b.has[hash]
	return ok
}

// ensureBase reads the image at path (once per version of the file), marks it
// as used and stores it under bases/<id>/ unless it is there already. sent is
// what that took.
func (s *S3) ensureBase(ctx context.Context, p string) (_ *storedBase, sent int64, _ error) {
	fh, err := os.Open(p)
	if err != nil {
		return nil, 0, fmt.Errorf("%w %s: %w", errLocalBase, p, err)
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%w %s is not a regular file", errLocalBase, p)
	}
	version := fileID(p, fi)
	s.baseMu.Lock()
	b := s.baseImages[version]
	s.baseMu.Unlock()
	if b == nil {
		if b, err = s.readBase(ctx, fh, fi.Size()); err != nil {
			return nil, 0, err
		}
		s.baseMu.Lock()
		if len(s.baseImages) >= maxBaseHints {
			clear(s.baseImages) // templates are few; an old version is read again
		}
		s.baseImages[version] = b
		s.baseMu.Unlock()
	}
	s.HintBase(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.has != nil && b.marked() {
		return &storedBase{b, b.has}, 0, nil
	}
	b.has = nil // it may have been deleted since
	if err := s.markBase(ctx, b); err != nil {
		return nil, 0, err
	}
	stored, err := s.readStoredBase(ctx, b)
	if err != nil {
		return nil, 0, err
	}
	if stored == nil {
		if stored, sent, err = s.storeBase(ctx, fh, b); err != nil {
			return nil, sent, err
		}
	}
	b.has = stored
	return &storedBase{b, stored}, sent, nil
}

// readBase hashes the blocks of an image. Its id is the hash of its list.
func (s *S3) readBase(ctx context.Context, fh *os.File, size int64) (*baseImage, error) {
	bs := s.blockSize()
	var mu sync.Mutex
	var entries []blockEntry
	err := scanBlocks(ctx, fh, size, bs, s.parallel(), func(i int64, p []byte) error {
		if allZero(p) {
			return nil
		}
		e := blockEntry{I: i, Hash: blockHash(p)}
		mu.Lock()
		entries = append(entries, e)
		mu.Unlock()
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w %s: %w", errLocalBase, fh.Name(), err)
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].I < entries[b].I })
	idx := &blockIndex{Format: blockIndexFormat, Size: size, BlockSize: bs, Blocks: entries}
	enc, err := idx.encode()
	if err != nil {
		return nil, err
	}
	return &baseImage{id: blockHash(enc), idx: idx}, nil
}

// readStoredBase returns the blocks of the image as stored, nil when it is
// not stored. A stored list that does not match the image is an error.
func (s *S3) readStoredBase(ctx context.Context, b *baseImage) (map[string]bool, error) {
	idx, _, err := s.readIndex(ctx, baseIndexKey(b.id), nil)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if idx.Size != b.idx.Size || idx.BlockSize != b.idx.BlockSize || len(idx.Blocks) != len(b.idx.Blocks) {
		return nil, fmt.Errorf("snapshot/s3: %s does not describe the image", baseIndexKey(b.id))
	}
	has := make(map[string]bool, len(idx.Blocks))
	for i, e := range idx.Blocks {
		if e.I != b.idx.Blocks[i].I || e.Hash != b.idx.Blocks[i].Hash || e.Base {
			return nil, fmt.Errorf("snapshot/s3: %s does not describe the image", baseIndexKey(b.id))
		}
		has[e.Hash] = has[e.Hash] || e.Z
	}
	return has, nil
}

// storeBase uploads an image's blocks, then its list: a list under bases/
// means that all its blocks are there.
func (s *S3) storeBase(ctx context.Context, fh *os.File, b *baseImage) (map[string]bool, int64, error) {
	space := baseSpace(b.id)
	have, err := s.listHashes(ctx, space+"blocks/") // what a stopped upload sent
	if err != nil {
		return nil, 0, err
	}
	want := map[int64]string{}
	claimed := map[string]bool{}
	for _, e := range b.idx.Blocks {
		if !kept(have, e.Hash) && !claimed[e.Hash] {
			claimed[e.Hash] = true
			want[e.I] = e.Hash
		}
	}
	var mu sync.Mutex
	var sent int64
	err = scanBlocks(ctx, fh, b.idx.Size, b.idx.BlockSize, s.parallel(), func(i int64, p []byte) error {
		h, ok := want[i]
		if !ok {
			return nil
		}
		if blockHash(p) != h {
			return fmt.Errorf("%w %s changed while it was read", errLocalBase, fh.Name())
		}
		z, n, err := s.putBlock(ctx, space, h, p)
		if err != nil {
			return err
		}
		mu.Lock()
		have[h] = z
		sent += int64(n)
		mu.Unlock()
		return nil
	})
	if err != nil {
		return nil, sent, err
	}
	stored := *b.idx
	stored.Blocks = make([]blockEntry, len(b.idx.Blocks))
	for i, e := range b.idx.Blocks {
		if !kept(have, e.Hash) {
			return nil, sent, fmt.Errorf("%w %s changed while it was read", errLocalBase, fh.Name())
		}
		e.Z = have[e.Hash]
		stored.Blocks[i] = e
	}
	enc, err := stored.encode()
	if err != nil {
		return nil, sent, err
	}
	if _, err := s.Put(ctx, baseIndexKey(b.id), bytes.NewReader(enc)); err != nil {
		return nil, sent, err
	}
	return have, sent + int64(len(enc)), nil
}

// HintBase implements BaseHinter.
func (s *S3) HintBase(p string) {
	s.baseMu.Lock()
	defer s.baseMu.Unlock()
	for i, h := range s.baseHints {
		if h == p {
			s.baseHints = append(s.baseHints[:i], s.baseHints[i+1:]...)
			break
		}
	}
	s.baseHints = append(s.baseHints, p)
	if len(s.baseHints) > maxBaseHints {
		s.baseHints = s.baseHints[len(s.baseHints)-maxBaseHints:]
	}
}

// maxBaseHints bounds the images a restore tries (most recent first).
const maxBaseHints = 8

func (s *S3) hints() []string {
	s.baseMu.Lock()
	defer s.baseMu.Unlock()
	out := make([]string, 0, len(s.baseHints))
	for i := len(s.baseHints) - 1; i >= 0; i-- {
		out = append(out, s.baseHints[i])
	}
	return out
}

// useSpace locks a sandbox space: uploads share it, a sweep has it alone.
func (s *S3) useSpace(space string, alone bool) (release func()) {
	s.spaceMu.Lock()
	l := s.spaces[space]
	if l == nil {
		l = &spaceLock{}
		s.spaces[space] = l
	}
	l.users++
	s.spaceMu.Unlock()
	if alone {
		l.Lock()
	} else {
		l.RLock()
	}
	return func() {
		if alone {
			l.Unlock()
		} else {
			l.RUnlock()
		}
		s.spaceMu.Lock()
		if l.users--; l.users == 0 {
			delete(s.spaces, space)
		}
		s.spaceMu.Unlock()
	}
}

type spaceLock struct {
	sync.RWMutex
	users int
}

func (s *S3) blockSize() int64 {
	if bs := s.Config.BlockSize; bs >= minBlockSize && bs <= maxBlockSize && bs%minBlockSize == 0 {
		return bs
	}
	return DefaultBlockSize
}

func (s *S3) parallel() int { return cmp.Or(max(s.Config.Parallel, 0), DefaultParallel) }

// DefaultParallel is how many blocks of a file are read, hashed and sent at once
// unless S3Config says otherwise.
const DefaultParallel = 8

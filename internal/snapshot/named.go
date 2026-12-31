package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

// NamedPrefix is where the parts of the named snapshot id are. They belong to
// no sandbox: nothing deletes them but a delete of the snapshot.
func NamedPrefix(id string) string { return "snapshots/" + id + "/" }

// StoredSize is what the blobs under prefix take in the store.
func StoredSize(ctx context.Context, s SnapshotStore, prefix string) (int64, error) {
	infos, err := s.List(ctx, prefix)
	if err != nil {
		return 0, err
	}
	d, onDisk := s.(*Disk)
	var n int64
	for _, in := range infos {
		size := in.Size
		if onDisk { // the files have holes
			if p, err := d.path(in.Key); err == nil {
				if fi, err := os.Stat(p); err == nil {
					size = diskUsage(fi)
				}
			}
		}
		n += size
	}
	return n, nil
}

// File is a part of a snapshot that is read in no order.
type File interface {
	io.ReaderAt
	io.Closer
	Size() int64
}

// OpenPart opens a part to read a little of it. On a store with blocks only
// those that are read are fetched; the others need a local copy of the part.
func OpenPart(ctx context.Context, s SnapshotStore, key string) (File, error) {
	if isBlocksKey(key) {
		switch s := s.(type) {
		case *S3:
			return s.openBlocks(ctx, key, nil)
		case *Sealed:
			return s.openBlocks(ctx, key)
		}
	}
	lp, ok := s.(LocalPather)
	if !ok {
		return nil, errors.New("snapshot: the store has no local files")
	}
	p, err := lp.LocalPath(key)
	if err != nil {
		return nil, err
	}
	fh, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	st, err := fh.Stat()
	if err != nil {
		fh.Close()
		return nil, err
	}
	return &localFile{fh, st.Size()}, nil
}

type localFile struct {
	*os.File
	size int64
}

func (f *localFile) Size() int64 { return f.size }

// keptBlocks is how many blocks an open file keeps in memory: the tables of a
// file system are in few places, which are read again and again.
const keptBlocks = 8

type blockFile struct {
	ctx context.Context
	r   *blockReader
	at  map[int64]blockEntry

	mu    sync.Mutex
	cache map[int64][]byte
	order []int64 // the least recently read first
}

func (s *S3) openBlocks(ctx context.Context, key string, sl *seals) (File, error) {
	idx, _, err := s.readIndex(ctx, key, sl)
	if err != nil {
		return nil, err
	}
	r, err := s.newBlockReader(key, idx, sl)
	if err != nil {
		return nil, err
	}
	f := &blockFile{ctx: ctx, r: r, at: make(map[int64]blockEntry, len(idx.Blocks)), cache: map[int64][]byte{}}
	for _, e := range idx.Blocks {
		f.at[e.I] = e
	}
	return f, nil
}

func (f *blockFile) Size() int64 { return f.r.idx.Size }

func (f *blockFile) Close() error {
	f.r.close()
	return nil
}

func (f *blockFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("snapshot: read at %d", off)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	done := 0
	for done < len(p) {
		at := off + int64(done)
		if at >= f.Size() {
			return done, io.EOF
		}
		n := at / f.r.idx.BlockSize
		b, err := f.block(n)
		if err != nil {
			return done, err
		}
		in := at % f.r.idx.BlockSize
		part := p[done:]
		part = part[:min(int64(len(part)), f.r.idx.length(n)-in)]
		if b == nil {
			clear(part)
		} else {
			copy(part, b[in:])
		}
		done += len(part)
	}
	return done, nil
}

// block returns block n, or nil when it is all zeros.
func (f *blockFile) block(n int64) ([]byte, error) {
	e, ok := f.at[n]
	if !ok {
		return nil, nil
	}
	b := f.cache[n]
	if b == nil {
		buf := f.r.s.buffer(f.r.idx.BlockSize)
		defer f.r.s.bufs.Put(buf)
		if err := f.r.run(f.ctx, fetchJob{e}, buf, func(_ blockEntry, p []byte) error {
			b = append([]byte(nil), p...)
			return nil
		}); err != nil {
			return nil, err
		}
		if len(f.order) == keptBlocks {
			delete(f.cache, f.order[0])
			f.order = f.order[1:]
		}
		f.cache[n] = b
	} else {
		for i, o := range f.order {
			if o == n {
				f.order = append(f.order[:i:i], f.order[i+1:]...)
				break
			}
		}
	}
	f.order = append(f.order, n)
	return b, nil
}

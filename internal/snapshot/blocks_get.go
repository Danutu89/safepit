package snapshot

import (
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// readIndex reads and checks the block list under key.
func (s *S3) readIndex(ctx context.Context, key string) (*blockIndex, string, error) {
	rc, version, err := s.get(ctx, key)
	if err != nil {
		return nil, "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, maxBlockIndex+1))
	if err != nil {
		return nil, "", fmt.Errorf("snapshot/s3: %s: %w", key, err)
	}
	if len(b) > maxBlockIndex {
		return nil, "", fmt.Errorf("snapshot/s3: %s is too big", key)
	}
	idx, err := parseBlockIndex(b)
	if err != nil {
		return nil, "", fmt.Errorf("snapshot/s3: %s: %w", key, err)
	}
	return idx, version, nil
}

// blockReader fetches the blocks of one list: those of the image from a local
// copy when it has the same bytes, the rest from the bucket, each checked
// against its hash.
type blockReader struct {
	s     *S3
	idx   *blockIndex
	space string
	local []*os.File
}

func (s *S3) newBlockReader(key string, idx *blockIndex) (*blockReader, error) {
	space := spaceOf(key)
	if space == "" {
		return nil, fmt.Errorf("snapshot/s3: %q has no block space", key)
	}
	r := &blockReader{s: s, idx: idx, space: space}
	if idx.Base != "" {
		for _, p := range s.hints() {
			if fh, err := os.Open(p); err == nil {
				r.local = append(r.local, fh)
			}
		}
	}
	return r, nil
}

func (r *blockReader) close() {
	for _, fh := range r.local {
		fh.Close()
	}
}

// read returns block e in buf, which holds BlockSize bytes.
func (r *blockReader) read(ctx context.Context, e blockEntry, buf []byte) ([]byte, error) {
	n := r.idx.length(e.I)
	p := buf[:n]
	key := blockKey(r.space, e.Hash, e.Z)
	if e.Base {
		for _, fh := range r.local {
			if got, _ := fh.ReadAt(p, e.I*r.idx.BlockSize); int64(got) == n && blockHash(p) == e.Hash {
				return p, nil
			}
		}
		key = blockKey(baseSpace(r.idx.Base), e.Hash, e.Z)
	}
	rc, _, err := r.s.get(ctx, key)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("snapshot/s3: block %d (%s) is missing: %w", e.I, key, err)
		}
		return nil, err
	}
	defer rc.Close()
	var body io.Reader = rc
	if e.Z {
		// Stored only when smaller than the block.
		zr := flate.NewReader(io.LimitReader(rc, n))
		defer zr.Close()
		body = zr
	}
	if _, err := io.ReadFull(body, p); err != nil {
		return nil, fmt.Errorf("snapshot/s3: block %d (%s): %w", e.I, key, err)
	}
	var one [1]byte
	if m, _ := body.Read(one[:]); m > 0 {
		return nil, fmt.Errorf("snapshot/s3: block %d (%s) is longer than %d bytes", e.I, key, n)
	}
	if blockHash(p) != e.Hash {
		return nil, fmt.Errorf("snapshot/s3: block %d (%s) does not match its hash", e.I, key)
	}
	return p, nil
}

// fetchAll reads every listed block, Parallel at a time, and hands each to
// put in no particular order. The first error stops it.
func (r *blockReader) fetchAll(ctx context.Context, put func(e blockEntry, p []byte) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	workers := r.s.parallel()
	entries := make(chan blockEntry)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, r.idx.BlockSize)
			for e := range entries {
				if ctx.Err() != nil {
					continue
				}
				p, err := r.read(ctx, e, buf)
				if err == nil {
					err = put(e, p)
				}
				if err != nil {
					cancel(err)
				}
			}
		}()
	}
feed:
	for _, e := range r.idx.Blocks {
		select {
		case entries <- e:
		case <-ctx.Done():
			break feed
		}
	}
	close(entries)
	wg.Wait()
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return ctx.Err()
}

// assemble writes the file a list describes to dst (temp file, rename), with
// holes for the blocks it does not list. It returns the list's ETag and the
// file's size.
func (s *S3) assemble(ctx context.Context, key, dst string) (string, int64, error) {
	idx, version, err := s.readIndex(ctx, key)
	if err != nil {
		return "", 0, err
	}
	r, err := s.newBlockReader(key, idx)
	if err != nil {
		return "", 0, err
	}
	defer r.close()
	tmp, err := createTempIn(filepath.Dir(dst), ".dl-*")
	if err != nil {
		return "", 0, err
	}
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if err := tmp.Truncate(idx.Size); err != nil {
		return "", 0, err
	}
	err = r.fetchAll(ctx, func(e blockEntry, p []byte) error {
		_, err := tmp.WriteAt(p, e.I*idx.BlockSize)
		return err
	})
	if err != nil {
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return "", 0, err
	}
	ok = true
	return version, idx.Size, nil
}

// getBlocks streams the file a list describes, in order, with Parallel
// blocks fetched ahead.
func (s *S3) getBlocks(ctx context.Context, key string) (io.ReadCloser, error) {
	idx, _, err := s.readIndex(ctx, key)
	if err != nil {
		return nil, err
	}
	r, err := s.newBlockReader(key, idx)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer r.close()
		defer cancel()
		pw.CloseWithError(r.stream(ctx, pw))
	}()
	return &cancelReader{PipeReader: pr, cancel: cancel}, nil
}

type cancelReader struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (c *cancelReader) Close() error {
	c.cancel()
	return c.PipeReader.Close()
}

// stream writes the file to w in order.
func (r *blockReader) stream(ctx context.Context, w io.Writer) error {
	type slot struct {
		e    blockEntry
		buf  []byte
		p    []byte
		err  error
		done chan struct{}
	}
	ctx, cancel := context.WithCancel(ctx)
	workers := r.s.parallel()
	free := make(chan []byte, workers)
	for range workers {
		free <- make([]byte, r.idx.BlockSize)
	}
	queue := make(chan *slot, workers)
	go func() {
		defer close(queue)
		for _, e := range r.idx.Blocks {
			var buf []byte
			select {
			case buf = <-free:
			case <-ctx.Done():
				return
			}
			sl := &slot{e: e, buf: buf, done: make(chan struct{})}
			go func() {
				sl.p, sl.err = r.read(ctx, sl.e, sl.buf)
				close(sl.done)
			}()
			select {
			case queue <- sl:
			case <-ctx.Done():
				<-sl.done
				return
			}
		}
	}()
	// Stop and wait for what is still being fetched, whatever happens.
	defer func() {
		cancel()
		for sl := range queue {
			<-sl.done
		}
	}()
	var pos int64
	for sl := range queue {
		<-sl.done
		if sl.err != nil {
			return sl.err
		}
		if err := writeZeros(w, sl.e.I*r.idx.BlockSize-pos); err != nil {
			return err
		}
		if _, err := w.Write(sl.p); err != nil {
			return err
		}
		pos = sl.e.I*r.idx.BlockSize + int64(len(sl.p))
		free <- sl.buf
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return writeZeros(w, r.idx.Size-pos)
}

var zeroBlock [64 << 10]byte

func writeZeros(w io.Writer, n int64) error {
	for n > 0 {
		m := min(n, int64(len(zeroBlock)))
		if _, err := w.Write(zeroBlock[:m]); err != nil {
			return err
		}
		n -= m
	}
	return nil
}

// fileID names a version of a local file.
func fileID(p string, fi os.FileInfo) string {
	var dev, ino uint64
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		dev, ino = uint64(st.Dev), uint64(st.Ino)
	}
	return fmt.Sprintf("%s\x00%d\x00%d\x00%d\x00%d", p, dev, ino, fi.Size(), fi.ModTime().UnixNano())
}

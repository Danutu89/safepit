package snapshot

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

// readIndex reads and checks the block list under key, sealed unless sl is nil.
func (s *S3) readIndex(ctx context.Context, key string, sl *seals) (*blockIndex, string, error) {
	b, version, err := s.getSmall(ctx, key, maxBlockIndex)
	if err != nil {
		return nil, "", err
	}
	var idx *blockIndex
	if sl != nil {
		idx, err = sl.openList(key, b, false)
	} else {
		idx, err = parseBlockIndex(b)
	}
	if err != nil {
		return nil, "", fmt.Errorf("snapshot/s3: %s: %w", key, err)
	}
	return idx, version, nil
}

// getSmall reads an object of at most limit bytes into memory, and its ETag.
func (s *S3) getSmall(ctx context.Context, key string, limit int64) ([]byte, string, error) {
	rc, version, err := s.get(ctx, key)
	if err != nil {
		return nil, "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, "", fmt.Errorf("snapshot/s3: %s: %w", key, err)
	}
	if int64(len(b)) > limit {
		return nil, "", fmt.Errorf("snapshot/s3: %s is too big", key)
	}
	return b, version, nil
}

// blockReader fetches the blocks of one list: those of the image from a local
// copy when it has the same bytes, the rest from the bucket, each checked
// against its hash.
type blockReader struct {
	s     *S3
	idx   *blockIndex
	space string
	local []*os.File
	user  *fetchUser
	sl    *seals // nil: the frames are not sealed
	// patience is how long a download that fails is tried again.
	patience time.Duration
}

func (s *S3) newBlockReader(key string, idx *blockIndex, sl *seals) (*blockReader, error) {
	space := spaceOf(key)
	if space == "" {
		return nil, fmt.Errorf("snapshot/s3: %q has no block space", key)
	}
	r := &blockReader{s: s, idx: idx, space: space, sl: sl, user: s.pool.user()}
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

// fetchBuffer is what one download needs. The store keeps them for the next.
type fetchBuffer struct {
	block []byte
	body  *bufio.Reader
	in    io.LimitedReader // of body, or of plain
	seal  []byte           // a sealed frame
	plain bytes.Reader     // and what was in it
	zr    io.ReadCloser
}

func (s *S3) buffer(blockSize int64) *fetchBuffer {
	b, _ := s.bufs.Get().(*fetchBuffer)
	if b == nil {
		b = &fetchBuffer{body: bufio.NewReaderSize(nil, 128<<10)}
	}
	if int64(cap(b.block)) < blockSize {
		b.block = make([]byte, blockSize)
	}
	b.block = b.block[:blockSize]
	return b
}

func (s *S3) putBuffer(b *fetchBuffer) {
	b.body.Reset(nil)
	s.bufs.Put(b)
}

// inflate returns a reader of what n bytes of b.body hold, deflated or not.
func (b *fetchBuffer) inflate(n int64, z bool) io.Reader {
	return b.inflateFrom(b.body, n, z)
}

// unsealed is inflate for the frame of a block that is sealed.
func (b *fetchBuffer) unsealed(sl *seals, e blockEntry) (io.Reader, error) {
	if int64(cap(b.seal)) < e.N {
		b.seal = make([]byte, e.N)
	}
	sealed := b.seal[:e.N]
	if _, err := io.ReadFull(b.body, sealed); err != nil {
		return nil, noEOF(err)
	}
	plain, err := unseal(sl.blocks, sealed, blockWith(e.Hash))
	if err != nil {
		return nil, err
	}
	b.plain.Reset(plain)
	return b.inflateFrom(&b.plain, int64(len(plain)), e.Z), nil
}

func (b *fetchBuffer) inflateFrom(r io.Reader, n int64, z bool) io.Reader {
	b.in = io.LimitedReader{R: r, N: n}
	if !z {
		return &b.in
	}
	if b.zr == nil {
		b.zr = flate.NewReader(&b.in)
	} else {
		b.zr.(flate.Resetter).Reset(&b.in, nil)
	}
	return b.zr
}

// ended reads the end of what inflate gave: there must be nothing left.
func (b *fetchBuffer) ended(r io.Reader) error {
	var one [1]byte
	switch n, err := io.ReadFull(r, one[:]); {
	case n > 0:
		return fmt.Errorf("%w: more than the block", errCorrupt)
	case err != io.EOF:
		return err
	}
	// The inflater may end before its input does.
	if _, err := io.Copy(io.Discard, &b.in); err != nil {
		return err
	}
	return nil
}

// fetchJob is one download: a block that is an object, or a stretch of a pack
// with the frames of these blocks, in the order in which they are there.
type fetchJob []blockEntry

// jobs cuts the reading of entries into downloads.
func (r *blockReader) jobs(entries []blockEntry) []fetchJob {
	var jobs []fetchJob
	packs := map[int][]blockEntry{}
	var order []int
	for _, e := range entries {
		if e.P == 0 {
			jobs = append(jobs, fetchJob{e})
			continue
		}
		if packs[e.P] == nil {
			order = append(order, e.P)
		}
		packs[e.P] = append(packs[e.P], e)
	}
	for _, p := range order {
		es := packs[p]
		slices.SortStableFunc(es, func(a, b blockEntry) int { return cmp.Compare(a.O, b.O) })
		from, end := 0, es[0].O+es[0].N
		for i := 1; i < len(es); i++ {
			if e := es[i]; e.O > end+packGap {
				jobs = append(jobs, es[from:i:i])
				from = i
			}
			end = max(end, es[i].O+es[i].N)
		}
		jobs = append(jobs, es[from:])
	}
	return jobs
}

// run does one download, with its place in the pool taken, and hands each block
// to put. What fails on its way is tried again, a few times at least and for
// r.patience; what is missing, damaged or refused by put is not.
func (r *blockReader) run(ctx context.Context, job fetchJob, b *fetchBuffer, put func(e blockEntry, p []byte) error) error {
	const tries = 3
	since := time.Now()
	for failed := 0; ; {
		n, err := r.try(ctx, job, b, put)
		var refused *putError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &refused):
			return refused.err
		case ctx.Err() != nil, errors.Is(err, ErrNotFound), errors.Is(err, errCorrupt):
			return err
		}
		if job = job[n:]; n > 0 {
			since, failed = time.Now(), 0
		}
		if failed++; failed >= tries && time.Since(since) >= r.patience {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(r.s.retryWait<<min(failed, 10), 5*time.Second)):
		}
	}
}

// putError is an error of the one who gets the blocks, not of the download.
type putError struct{ err error }

func (e *putError) Error() string { return e.err.Error() }

// try is one attempt of run. It returns how many blocks it handed over.
func (r *blockReader) try(ctx context.Context, job fetchJob, b *fetchBuffer, put func(e blockEntry, p []byte) error) (done int, err error) {
	e := job[0]
	if e.P == 0 {
		p, err := r.object(ctx, e, b)
		if err != nil {
			return 0, err
		}
		if err := put(e, p); err != nil {
			return 0, &putError{err}
		}
		return 1, nil
	}
	key := packKey(r.space, r.idx.Packs[e.P-1])
	pos, end := e.O, int64(0)
	for _, e := range job {
		end = max(end, e.O+e.N)
	}
	rc, err := r.s.getRange(ctx, key, pos, end-pos)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			err = fmt.Errorf("snapshot/s3: pack %s is missing: %w", key, err)
		}
		return 0, err
	}
	defer rc.Close()
	b.body.Reset(rc)
	var last blockEntry
	var p []byte
	for i, e := range job {
		fail := func(err error) (int, error) {
			return i, fmt.Errorf("snapshot/s3: block %d (in %s): %w", e.I, key, err)
		}
		// Several blocks may have the same bytes, and one frame.
		if i == 0 || e.O != last.O || e.N != last.N || e.Hash != last.Hash || e.Z != last.Z || r.idx.length(e.I) != int64(len(p)) {
			if e.O < pos {
				return fail(fmt.Errorf("%w: frames overlap", errCorrupt))
			}
			if _, err := io.CopyN(io.Discard, b.body, e.O-pos); err != nil {
				return fail(noEOF(err))
			}
			p = b.block[:r.idx.length(e.I)]
			var fr io.Reader
			if r.sl == nil {
				fr = b.inflate(e.N, e.Z)
			} else if fr, err = b.unsealed(r.sl, e); err != nil {
				return fail(err)
			}
			if err := readFrame(fr, p); err != nil {
				return fail(b.damaged(err))
			}
			if err := b.ended(fr); err != nil {
				return fail(b.damaged(err))
			}
			if blockHash(p) != e.Hash {
				return fail(fmt.Errorf("%w: it does not match its hash", errCorrupt))
			}
			pos, last = e.O+e.N, e
		}
		if err := put(e, p); err != nil {
			return i, &putError{err}
		}
	}
	return len(job), nil
}

// damaged tells an error of the bytes from one of the connection: a stretch
// that arrived in full and can't be read is damaged.
func (b *fetchBuffer) damaged(err error) error {
	var bad flate.CorruptInputError
	if errors.As(err, &bad) || b.in.N == 0 && (err == io.EOF || err == io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", errCorrupt, err)
	}
	return noEOF(err)
}

func noEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// object returns a block that is an object of its own, in b.block.
func (r *blockReader) object(ctx context.Context, e blockEntry, b *fetchBuffer) ([]byte, error) {
	n := r.idx.length(e.I)
	p := b.block[:n]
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
	b.body.Reset(rc)
	limit := n + 1
	if e.Z {
		limit = n // stored only when smaller than the block
	}
	body := b.inflate(limit, e.Z)
	if _, err := io.ReadFull(body, p); err != nil {
		return nil, fmt.Errorf("snapshot/s3: block %d (%s): %w", e.I, key, b.damaged(err))
	}
	var one [1]byte
	if m, _ := io.ReadFull(body, one[:]); m > 0 {
		return nil, fmt.Errorf("snapshot/s3: block %d (%s): %w: it is longer than %d bytes", e.I, key, errCorrupt, n)
	}
	if blockHash(p) != e.Hash {
		return nil, fmt.Errorf("snapshot/s3: block %d (%s): %w: it does not match its hash", e.I, key, errCorrupt)
	}
	return p, nil
}

// fetch does the jobs, as many at a time as the pool gives this file, and
// hands each block to put in no particular order. The first error stops it.
// before, unless it is nil, may cut a job when its turn comes.
func (r *blockReader) fetch(ctx context.Context, jobs []fetchJob, before func(fetchJob) fetchJob, put func(e blockEntry, p []byte) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	todo := make(chan fetchJob)
	var wg sync.WaitGroup
	for range min(r.s.pool.size, len(jobs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range todo {
				if err := r.inTurn(ctx, job, before, put); err != nil {
					cancel(err)
				}
			}
		}()
	}
feed:
	for _, job := range jobs {
		select {
		case todo <- job:
		case <-ctx.Done():
			break feed
		}
	}
	close(todo)
	wg.Wait()
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return ctx.Err()
}

func (r *blockReader) inTurn(ctx context.Context, job fetchJob, before func(fetchJob) fetchJob, put func(e blockEntry, p []byte) error) error {
	leave, err := r.user.enter(ctx, false)
	if err != nil {
		return err
	}
	defer leave()
	if before != nil {
		if job = before(job); len(job) == 0 {
			return nil
		}
	}
	b := r.s.buffer(r.idx.BlockSize)
	defer r.s.putBuffer(b)
	return r.run(ctx, job, b, put)
}

// assemble writes the file a list describes to dst (temp file, rename), with
// holes for the blocks it does not list. It returns the list's ETag and the
// file's size.
func (s *S3) assemble(ctx context.Context, key, dst string, sl *seals) (string, int64, error) {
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
	version, size, err := s.assembleTo(ctx, key, tmp, sl)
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
	return version, size, nil
}

func (s *S3) assembleTo(ctx context.Context, key string, f *os.File, sl *seals) (version string, size int64, err error) {
	idx, version, err := s.readIndex(ctx, key, sl)
	if err != nil {
		return "", 0, err
	}
	r, err := s.newBlockReader(key, idx, sl)
	if err != nil {
		return "", 0, err
	}
	defer r.close()
	return version, idx.Size, r.copyTo(ctx, f)
}

// copyTo makes f, a new file, the file of the list. Zero pages stay holes, as in
// the file that was stored.
func (r *blockReader) copyTo(ctx context.Context, f *os.File) error {
	if err := f.Truncate(r.idx.Size); err != nil {
		return err
	}
	return r.fetch(ctx, r.jobs(r.idx.Blocks), nil, func(e blockEntry, p []byte) error {
		return writeNonZero(f, p, e.I*r.idx.BlockSize)
	})
}

// getBlocks streams the file a list describes, in order, with Parallel
// blocks fetched ahead.
func (s *S3) getBlocks(ctx context.Context, key string, sl *seals) (io.ReadCloser, error) {
	idx, _, err := s.readIndex(ctx, key, sl)
	if err != nil {
		return nil, err
	}
	r, err := s.newBlockReader(key, idx, sl)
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
		buf  *fetchBuffer
		p    []byte
		err  error
		done chan struct{}
	}
	ctx, cancel := context.WithCancel(ctx)
	workers := r.s.parallel()
	free := make(chan *fetchBuffer, workers)
	for range workers {
		free <- r.s.buffer(r.idx.BlockSize)
	}
	queue := make(chan *slot, workers)
	go func() {
		defer close(queue)
		for _, e := range r.idx.Blocks {
			var buf *fetchBuffer
			select {
			case buf = <-free:
			case <-ctx.Done():
				return
			}
			sl := &slot{e: e, buf: buf, done: make(chan struct{})}
			go func() {
				defer close(sl.done)
				leave, err := r.user.enter(ctx, false)
				if err != nil {
					sl.err = err
					return
				}
				defer leave()
				sl.err = r.run(ctx, fetchJob{sl.e}, sl.buf, func(_ blockEntry, p []byte) error {
					sl.p = p
					return nil
				})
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

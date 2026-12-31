package snapshot

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
)

// Packs.
//
// Blocks that are not in the template's image are stored several to an object,
// so that a restore takes an eighth of the requests:
//
//	sandboxes/<id>/packs/<sha256>   frames, one after another; named by its bytes
//
// A frame is one block without its zero pages: a bitmap with a bit for each
// 4 KiB page of the block, the lowest bit of the first byte for the first page,
// then the pages whose bit is set. It is deflated when that saves an eighth.
// The list (format 2) says for each block in which pack its frame is, where it
// starts and how long it is; the hash is still that of the whole block, zeros
// included, so a block is recognized whatever it is stored as.
//
// A pack stays as long as a list names it. When less than half of an older pack
// is in use, the next snapshot sends the blocks it needs from it again, and the
// pack goes with the sweep.

const (
	// DefaultPackSize is the size of a pack unless S3Config says otherwise.
	DefaultPackSize = 8 << 20
	minPackSize     = 1 << 20
	maxPackSize     = 64 << 20

	// packGap is what a download reads and drops between two frames it wants,
	// rather than be two requests.
	packGap = 256 << 10
)

// errCorrupt marks stored bytes that are not what their list says.
var errCorrupt = errors.New("the stored bytes are damaged")

func packKey(space, id string) string { return space + "packs/" + id }

// maxFrame is the longest frame of a block of n bytes.
func maxFrame(n int64) int64 { return (n+copyPage-1)/copyPage/8 + 1 + n }

// appendFrame appends the frame of block p, not deflated, to b.
func appendFrame(b, p []byte) []byte {
	pages := (len(p) + copyPage - 1) / copyPage
	at := len(b)
	b = append(b, make([]byte, (pages+7)/8)...)
	for i := range pages {
		page := p[i*copyPage : min((i+1)*copyPage, len(p))]
		if !isZero(page) {
			b[at+i/8] |= 1 << (i % 8)
			b = append(b, page...)
		}
	}
	return b
}

// readFrame reads the frame of a block into p, which has the block's length.
func readFrame(r io.Reader, p []byte) error {
	pages := (len(p) + copyPage - 1) / copyPage
	var few [64]byte
	bits := few[:]
	if n := (pages + 7) / 8; n <= len(few) {
		bits = few[:n]
	} else {
		bits = make([]byte, n)
	}
	if _, err := io.ReadFull(r, bits); err != nil {
		return err
	}
	has := func(i int) bool { return bits[i/8]&(1<<(i%8)) != 0 }
	for i := pages; i < 8*len(bits); i++ {
		if has(i) {
			return fmt.Errorf("%w: a page past the end of its block", errCorrupt)
		}
	}
	for from := 0; from < pages; {
		to := from + 1
		for to < pages && has(to) == has(from) {
			to++
		}
		run := p[from*copyPage : min(to*copyPage, len(p))]
		if !has(from) {
			clear(run)
		} else if _, err := io.ReadFull(r, run); err != nil {
			return err
		}
		from = to
	}
	return nil
}

// packWriter fills packs with frames and uploads them.
type packWriter struct {
	s     *S3
	space string
	size  int64

	uploads chan struct{} // a place for each upload under way
	wg      sync.WaitGroup

	mu    sync.Mutex
	ids   []string // of every pack the list may name; empty until its bytes are complete
	known map[string]int
	cur   []byte
	at    int // the pack that cur becomes
	spare [][]byte
	sent  int64
	err   error
}

func (s *S3) newPackWriter(space string) *packWriter {
	return &packWriter{s: s, space: space, size: s.packSize(), known: map[string]int{},
		// Each has a whole pack in memory.
		uploads: make(chan struct{}, max(1, s.parallel()/2))}
}

// add puts a frame in a pack and says where it is, as P, O and N of an entry.
func (w *packWriter) add(ctx context.Context, frame []byte) (p int, off, n int64, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, 0, 0, w.err
	}
	if len(w.cur) > 0 && int64(len(w.cur)+len(frame)) > w.size {
		// The others wait for the lock meanwhile, which is what keeps the
		// memory bounded when the bucket is slower than the disk.
		if err := w.flush(ctx); err != nil {
			return 0, 0, 0, err
		}
	}
	if len(w.cur) == 0 {
		w.ids = append(w.ids, "")
		w.at = len(w.ids)
	}
	off = int64(len(w.cur))
	w.cur = append(w.cur, frame...)
	return w.at, off, int64(len(frame)), nil
}

// keep returns the number of a pack that is already stored.
func (w *packWriter) keep(id string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if n, ok := w.known[id]; ok {
		return n
	}
	w.ids = append(w.ids, id)
	w.known[id] = len(w.ids)
	return len(w.ids)
}

// flush starts the upload of the current pack. Caller holds w.mu.
func (w *packWriter) flush(ctx context.Context) error {
	if len(w.cur) == 0 {
		return nil
	}
	select {
	case w.uploads <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	body, id := w.cur, blockHash(w.cur)
	w.ids[w.at-1], w.cur = id, nil
	if n := len(w.spare); n > 0 {
		w.cur, w.spare = w.spare[n-1], w.spare[:n-1]
	}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		err := w.s.putChecked(ctx, packKey(w.space, id), body)
		<-w.uploads
		w.mu.Lock()
		defer w.mu.Unlock()
		if err != nil {
			w.err = errors.Join(w.err, err)
			return
		}
		w.sent += int64(len(body))
		w.spare = append(w.spare, body[:0])
	}()
	return nil
}

// close uploads what is left and waits for all of it. After an error of the
// caller nothing more is sent.
func (w *packWriter) close(ctx context.Context, failed bool) error {
	var err error
	if !failed {
		w.mu.Lock()
		if err = w.err; err == nil {
			err = w.flush(ctx)
		}
		w.mu.Unlock()
	}
	w.wg.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	return err
}

// putChecked stores a small object, with Content-MD5 to have the endpoint check
// what it got: the payload is not signed.
func (s *S3) putChecked(ctx context.Context, key string, body []byte) error {
	u, err := s.objectURL(key, nil)
	if err != nil {
		return err
	}
	sum := md5.Sum(body)
	resp, err := s.send(ctx, http.MethodPut, u, body, map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(sum[:])})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s3HTTPError("put "+key, resp)
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

// frame is block p as a frame, deflated when that saves an eighth, valid until
// the next call.
func (d *deflater) frame(p []byte) (b []byte, z bool) {
	d.raw = appendFrame(d.raw[:0], p)
	if c := d.deflate(d.raw); len(c) <= len(d.raw)-len(d.raw)/8 {
		return c, true
	}
	return d.raw, false
}

// storedBlock is where a sandbox's space has a block: an object of its own
// (pack is empty) or a frame.
type storedBlock struct {
	z      bool
	pack   string
	off, n int64
}

// readSpace returns the blocks stored in a sandbox's space, by hash. Blocks in
// packs are found through the lists that name them. Those of packs that are
// mostly unused are left out. With sl only those that are sealed with it count.
func (s *S3) readSpace(ctx context.Context, space string, sl *seals) (map[string]storedBlock, error) {
	infos, err := s.List(ctx, space)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	have, sizes := map[string]storedBlock{}, map[string]int64{}
	var lists []string
	for _, in := range infos {
		name := path.Base(in.Key)
		if h, z, ok := blockName(name); ok && in.Key == blockKey(space, h, z) {
			if sl != nil {
				continue
			}
			have[h] = storedBlock{z: have[h].z || z}
		} else if isHash(name) && in.Key == packKey(space, name) {
			sizes[name] = in.Size
		} else if isBlocksKey(in.Key) {
			lists = append(lists, in.Key)
		}
	}
	if len(sizes) == 0 {
		return have, nil
	}
	packed, used := map[string]storedBlock{}, map[string]int64{}
	for _, key := range lists {
		idx, err := s.anyList(ctx, key, sl)
		if err != nil {
			// It is only a saving: what it names is sent again.
			if ctx.Err() != nil {
				return nil, err
			}
			continue
		}
		for _, e := range idx.Blocks {
			if e.P == 0 {
				continue
			}
			b := storedBlock{z: e.Z, pack: idx.Packs[e.P-1], off: e.O, n: e.N}
			if old, ok := packed[e.Hash]; ok && old == b {
				continue
			}
			packed[e.Hash] = b
			used[b.pack] += b.n
		}
	}
	for h, b := range packed {
		if _, ok := have[h]; !ok && b.off+b.n <= sizes[b.pack] && used[b.pack] >= sizes[b.pack]/2 {
			have[h] = b
		}
	}
	return have, nil
}

// anyList reads a list of whatever snapshot of the space.
func (s *S3) anyList(ctx context.Context, key string, sl *seals) (*blockIndex, error) {
	if sl == nil {
		idx, _, err := s.readIndex(ctx, key, nil)
		return idx, err
	}
	b, _, err := s.getSmall(ctx, key, maxBlockIndex)
	if err != nil {
		return nil, err
	}
	return sl.openList(key, b, true)
}

// packName reports whether key is a pack of the space.
func packName(space, key string) bool {
	id, ok := strings.CutPrefix(key, space+"packs/")
	return ok && isHash(id)
}

// packSize is 0 when blocks are stored one to an object.
func (s *S3) packSize() int64 {
	switch n := s.Config.PackSize; {
	case n < 0:
		return 0
	case n >= minPackSize && n <= maxPackSize:
		return n
	}
	return DefaultPackSize
}

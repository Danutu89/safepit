package snapshot

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

// Deleting template images from a bucket that several nodes write to.
//
// The nodes share nothing but the bucket, so the bucket is where a node and a
// prune see each other. Beside the image's list and blocks there are
//
//	bases/<image id>/used            written by a node before it uses the image
//	bases/<image id>/retired/<run>   written by a prune before it deletes it
//
// A node writes "used" first and looks for "retired" next; a prune writes
// "retired" first and looks at "used" next. So at least one of them sees the
// other, whatever the order: the node then sends the blocks with the sandbox,
// and the prune leaves the image alone. This needs an endpoint where a read
// sees every write that ended before it, as S3 is.
//
// A node may name an image in a list for baseMarkEvery after it marked it. A
// prune takes only images that nobody marked or wrote to for minBaseAge or
// more, by the clock of the endpoint, and reads every list again after
// "retired" is there.
//
// A node from before the marks writes none, so a prune can't see it: that is
// why nothing runs this by itself.

const (
	// baseMarkEvery is how long a mark lets this process name the image.
	baseMarkEvery = time.Hour
	// minBaseAge is the shortest age PruneBases takes. It is many times
	// baseMarkEvery, for clocks and slow requests.
	minBaseAge = 24 * time.Hour
	// maxPruneTime bounds one prune, so that a mark older than minBaseAge
	// belongs to one that is dead.
	maxPruneTime = minBaseAge / 2
)

// errBaseGone is a template image that was deleted from the store, or is about
// to be.
var errBaseGone = errors.New("snapshot/s3: the template image was removed from the store")

func (b *baseImage) marked() bool {
	if b.used.IsZero() {
		return false
	}
	// By the wall clock too: the other one stops while a machine sleeps.
	wall := time.Now().Round(0).Sub(b.used.Round(0))
	return time.Since(b.used) < baseMarkEvery && wall >= 0 && wall < baseMarkEvery
}

// markBase tells a prune that this process uses the image. It fails with
// errBaseGone when a prune has it. Call it with b.mu held, and look for the
// image's list after it.
func (s *S3) markBase(ctx context.Context, b *baseImage) error {
	b.used = time.Time{}
	now := time.Now()
	if err := s.putSmall(ctx, baseSpace(b.id)+"used"); err != nil {
		return err
	}
	stones, err := s.List(ctx, baseSpace(b.id)+"retired/")
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if len(stones) > 0 {
		return errBaseGone
	}
	b.used = now
	return nil
}

// keepBase returns nil if a list written now may name the blocks of the image
// as sb has them.
func (s *S3) keepBase(ctx context.Context, sb *storedBase) error {
	b := sb.img
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.has == nil || !b.marked() {
		b.has = nil
		if err := s.markBase(ctx, b); err != nil {
			return err
		}
		stored, err := s.readStoredBase(ctx, b)
		if err != nil {
			return err
		}
		b.has = stored
	}
	// Deleted and stored again, it may have other blocks deflated.
	if b.has == nil || !maps.Equal(b.has, sb.has) {
		return errBaseGone
	}
	return nil
}

// putSmall writes the time under key.
func (s *S3) putSmall(ctx context.Context, key string) error {
	u, err := s.objectURL(key, nil)
	if err != nil {
		return err
	}
	resp, err := s.send(ctx, http.MethodPut, u, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s3HTTPError("put "+key, resp)
	}
	return nil
}

// PruneOptions says what PruneBases does.
type PruneOptions struct {
	// OlderThan is how long nobody may have used or written an image, at
	// least 24 hours.
	OlderThan time.Duration
	// Delete deletes the images; without it they are only reported.
	Delete bool
}

// The states of a BaseReport.
const (
	BaseInUse   = "in use"  // a snapshot names it
	BaseRecent  = "recent"  // nobody names it, but it was used a short time ago
	BaseUnknown = "unknown" // it has objects this version doesn't know
	BaseUnused  = "unused"  // it would be deleted
	BaseDeleted = "deleted"
)

// BaseReport is one template image in the store.
type BaseReport struct {
	ID       string
	State    string
	Bytes    int64
	LastUsed time.Time // when it was last written or marked as used
}

// PruneBases deletes the template images that no block list names, of any
// sandbox on any node, and that nobody used for opt.OlderThan. It reads every
// list of the store, twice when it deletes; one it can't read stops it before
// anything is deleted. Nodes may write meanwhile, except those from before
// image marks (see above).
func (s *S3) PruneBases(ctx context.Context, opt PruneOptions) ([]BaseReport, error) {
	if opt.OlderThan < minBaseAge {
		return nil, fmt.Errorf("snapshot: images used less than %v ago may be in use: %v is too short", minBaseAge, opt.OlderThan)
	}
	return s.pruneBases(ctx, opt)
}

func (s *S3) pruneBases(ctx context.Context, opt PruneOptions) ([]BaseReport, error) {
	ctx, cancel := context.WithTimeout(ctx, maxPruneTime)
	defer cancel()
	bases, err := s.surveyBases(ctx)
	if err != nil {
		return nil, err
	}
	// The clock of this machine only picks what to look at again.
	now := time.Now()
	if !opt.Delete {
		return reportBases(bases, now, opt.OlderThan, nil), nil
	}

	run := rand.Text()
	stones := map[string]bool{} // images with a mark of this run that is to go
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		for id := range stones {
			_ = s.Delete(cctx, retiredKey(id, run))
		}
	}()
	for id, b := range bases {
		if b.state(now, opt.OlderThan) != BaseUnused {
			continue
		}
		stones[id] = true
		if err := s.putSmall(ctx, retiredKey(id, run)); err != nil {
			return nil, err
		}
	}
	if len(stones) > 0 {
		if bases, err = s.surveyBases(ctx); err != nil {
			return nil, err
		}
	}
	deleted := map[string]bool{}
	for id, b := range bases {
		at, ok := b.retired[retiredKey(id, run)]
		if !ok || b.state(at, opt.OlderThan) != BaseUnused {
			continue
		}
		// From here on the mark stays unless everything is gone: a node must
		// not take what is left for an image.
		delete(stones, id)
		if err := s.deleteBase(ctx, id, run, b); err != nil {
			return reportBases(bases, now, opt.OlderThan, deleted), fmt.Errorf("snapshot/s3: delete image %s: %w", id, err)
		}
		deleted[id] = true
	}
	// What a prune that died left behind keeps nodes from using an image.
	for id, b := range bases {
		for key, at := range b.retired {
			if !deleted[id] && !at.IsZero() && now.Sub(at) > minBaseAge {
				if err := s.Delete(ctx, key); err != nil {
					return reportBases(bases, now, opt.OlderThan, deleted), err
				}
			}
		}
	}
	return reportBases(bases, now, opt.OlderThan, deleted), nil
}

func retiredKey(id, run string) string { return baseSpace(id) + "retired/" + run }

// deleteBase deletes the list first, then the blocks, and the mark of the run
// last.
func (s *S3) deleteBase(ctx context.Context, id, run string, b *storedImage) error {
	if err := s.Delete(ctx, baseIndexKey(id)); err != nil {
		return err
	}
	err := s.eachKey(ctx, b.keys, func(ctx context.Context, key string) error { return s.Delete(ctx, key) })
	if err != nil {
		return err
	}
	for key, at := range b.retired {
		if own := b.retired[retiredKey(id, run)]; own.Sub(at) > minBaseAge {
			if err := s.Delete(ctx, key); err != nil {
				return err
			}
		}
	}
	return s.Delete(ctx, retiredKey(id, run))
}

// storedImage is what the store has under bases/<id>/.
type storedImage struct {
	keys    []string // the list, the blocks and the mark of the nodes
	bytes   int64
	newest  time.Time            // of keys
	retired map[string]time.Time // the marks of prunes
	named   bool                 // by a list
	odd     bool                 // it has something else, or something without a date
}

func (b *storedImage) state(now time.Time, olderThan time.Duration) string {
	switch {
	case b.named:
		return BaseInUse
	case b.odd:
		return BaseUnknown
	case len(b.keys) == 0 || now.Sub(b.newest) < olderThan:
		return BaseRecent
	}
	return BaseUnused
}

// surveyBases lists the images of the store and reads every block list to see
// which ones are named.
func (s *S3) surveyBases(ctx context.Context) (map[string]*storedImage, error) {
	bases := map[string]*storedImage{}
	var lists []string
	err := s.walk(ctx, "", func(in Info) {
		rest, ok := strings.CutPrefix(in.Key, "bases/")
		if !ok {
			if isBlocksKey(in.Key) {
				lists = append(lists, in.Key)
			}
			return
		}
		id, name, _ := strings.Cut(rest, "/")
		if !isHash(id) {
			return
		}
		b := bases[id]
		if b == nil {
			b = &storedImage{retired: map[string]time.Time{}}
			bases[id] = b
		}
		if in.ModTime.IsZero() {
			b.odd = true
		}
		if strings.HasPrefix(name, "retired/") {
			b.retired[in.Key] = in.ModTime
			return
		}
		if h, z, ok := blockName(path.Base(name)); in.Key != baseIndexKey(id) && name != "used" && (!ok || in.Key != blockKey(baseSpace(id), h, z)) {
			b.odd = true
		}
		b.keys = append(b.keys, in.Key)
		b.bytes += in.Size
		if in.ModTime.After(b.newest) {
			b.newest = in.ModTime
		}
	})
	if err != nil {
		return nil, err
	}
	if len(bases) == 0 {
		return bases, nil
	}
	var mu sync.Mutex
	err = s.eachKey(ctx, lists, func(ctx context.Context, key string) error {
		names, err := s.readNames(ctx, key)
		if errors.Is(err, ErrNotFound) {
			return nil // deleted since the listing: it names nothing
		}
		if err != nil {
			return fmt.Errorf("snapshot/s3: a list that can't be read may name any image: %w", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if b := bases[names.base]; b != nil {
			b.named = true
		}
		return nil
	})
	return bases, err
}

// eachKey calls fn for the keys, Parallel at a time. The first error stops it.
func (s *S3) eachKey(ctx context.Context, keys []string, fn func(context.Context, string) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next := make(chan string)
	var wg sync.WaitGroup
	for range s.parallel() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for key := range next {
				if ctx.Err() != nil {
					continue
				}
				if err := fn(ctx, key); err != nil {
					cancel(err)
				}
			}
		}()
	}
feed:
	for _, key := range keys {
		select {
		case next <- key:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	return context.Cause(ctx)
}

func reportBases(bases map[string]*storedImage, now time.Time, olderThan time.Duration, deleted map[string]bool) []BaseReport {
	out := make([]BaseReport, 0, len(bases))
	for _, id := range slices.Sorted(maps.Keys(bases)) {
		b := bases[id]
		if len(b.keys) == 0 {
			continue // only marks of prunes
		}
		r := BaseReport{ID: id, State: b.state(now, olderThan), Bytes: b.bytes, LastUsed: b.newest}
		if deleted[id] {
			r.State = BaseDeleted
		}
		out = append(out, r)
	}
	return out
}

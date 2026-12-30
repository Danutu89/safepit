package node

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const (
	importPlaces   = 4
	importPerOwner = 2 // so the stuck ones of one owner leave places to the others
)

// Shorter in tests.
var importWait, importTime = proto.ImportWait, proto.ImportTime

// importRoomPoll is how often an import looks again whether the disk has room.
// Once it has run for importPatience, it no longer counts what others only say
// that they will write: a layer may be announced and never come.
var importRoomPoll, importPatience = time.Second, 5 * time.Minute

// imports is who may import an image, and what for. Several may download, which
// is mostly waiting for a registry, but one at a time writes files: each image
// is written twice, and the disk is that of the sandboxes.
type imports struct {
	mu      sync.Mutex
	waiting []*importTurn // the first one that may is next
	running []*importTurn // the oldest first
	coming  int64         // bytes that the disk has to have room for beside what is on it

	writing chan struct{} // the place of the one that writes files
}

type importTurn struct {
	owner string        // "" from a gateway that doesn't say
	ready chan struct{} // closed when it is running
	since time.Time     // when that was
}

func newImports() *imports { return &imports{writing: make(chan struct{}, 1)} }

// enter waits for a place.
func (q *imports) enter(ctx context.Context, owner string) (*importTurn, error) {
	t := &importTurn{owner: owner, ready: make(chan struct{})}
	q.mu.Lock()
	q.waiting = append(q.waiting, t)
	q.next()
	q.mu.Unlock()
	select {
	case <-t.ready:
		return t, nil
	case <-ctx.Done():
		q.leave(t)
		return nil, ctx.Err()
	}
}

func (q *imports) leave(t *importTurn) {
	q.mu.Lock()
	defer q.mu.Unlock()
	is := func(o *importTurn) bool { return o == t }
	q.waiting, q.running = slices.DeleteFunc(q.waiting, is), slices.DeleteFunc(q.running, is)
	q.next()
}

// next gives the free places away. Caller holds q.mu.
func (q *imports) next() {
	for len(q.running) < importPlaces {
		i := slices.IndexFunc(q.waiting, func(t *importTurn) bool {
			has := 0
			for _, r := range q.running {
				if r.owner == t.owner {
					has++
				}
			}
			return t.owner == "" || has < importPerOwner
		})
		if i < 0 {
			return
		}
		t := q.waiting[i]
		q.waiting = slices.Delete(q.waiting, i, i+1)
		q.running, t.since = append(q.running, t), time.Now()
		close(t.ready)
	}
}

// write waits for the turn to write files.
func (q *imports) write(ctx context.Context) (done func(), err error) {
	select {
	case q.writing <- struct{}{}:
		return func() { <-q.writing }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// hold keeps room on the disk for size bytes that are about to be written.
func (q *imports) hold(size int64) (came func(int64)) {
	q.came(-size)
	return q.came
}

func (q *imports) came(n int64) {
	q.mu.Lock()
	q.coming -= n
	q.mu.Unlock()
}

// take is hold once the disk has that room, after all that is on its way
// already. fits says whether it has. Without room, the oldest import fails when
// nothing is on its way, and the others wait for what it leaves.
func (q *imports) take(ctx context.Context, t *importTurn, size int64, fits func(int64) error) (came func(int64), err error) {
	for {
		q.mu.Lock()
		all := size + q.coming
		if time.Since(t.since) > importPatience {
			all = size
		}
		err := fits(all)
		last := q.coming == 0 && len(q.running) > 0 && q.running[0] == t
		if err == nil {
			q.coming += size
		}
		q.mu.Unlock()
		if err == nil {
			return q.came, nil
		}
		if last {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(importRoomPoll):
		}
	}
}

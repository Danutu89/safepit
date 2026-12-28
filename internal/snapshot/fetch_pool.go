package snapshot

import (
	"context"
	"slices"
	"sync"
)

// DefaultWorkers is how many downloads of blocks a node has under way at once
// unless S3Config says otherwise.
const DefaultWorkers = 64

// fetchPool shares the downloads of a node between the files it restores. One
// file alone may have all of them. With several, a free place goes to the file
// that has the fewest under way, so they end up with equal parts; nothing is
// taken back, but a download is at most a pack.
//
// An urgent download, of memory that a guest waits for, goes before all others
// and may use a few places more than there are.
type fetchPool struct {
	size, spare int

	mu      sync.Mutex
	active  int
	urgent  []*fetchTurn
	waiting []*fetchUser // those with turns, in the order in which they were last served
}

type fetchUser struct {
	pool   *fetchPool
	active int
	turns  []*fetchTurn
}

type fetchTurn struct {
	user    *fetchUser
	granted chan struct{}
}

func newFetchPool(size int) *fetchPool {
	return &fetchPool{size: size, spare: max(1, size/8)}
}

// user is one file's part in the pool.
func (p *fetchPool) user() *fetchUser { return &fetchUser{pool: p} }

// enter waits for a place. leave gives it back.
func (u *fetchUser) enter(ctx context.Context, urgent bool) (leave func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, t := u.pool, &fetchTurn{user: u, granted: make(chan struct{})}
	p.mu.Lock()
	if urgent {
		p.urgent = append(p.urgent, t)
	} else {
		if len(u.turns) == 0 {
			p.waiting = append(p.waiting, u)
		}
		u.turns = append(u.turns, t)
	}
	p.grant()
	p.mu.Unlock()
	select {
	case <-t.granted:
		return sync.OnceFunc(u.leave), nil
	case <-ctx.Done():
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-t.granted: // meanwhile
		u.active--
		p.active--
		p.grant()
	default:
		p.forget(t)
	}
	return nil, ctx.Err()
}

func (u *fetchUser) leave() {
	u.pool.mu.Lock()
	defer u.pool.mu.Unlock()
	u.active--
	u.pool.active--
	u.pool.grant()
}

// forget removes a turn that nobody waits for any more. Caller holds p.mu.
func (p *fetchPool) forget(t *fetchTurn) {
	is := func(o *fetchTurn) bool { return o == t }
	p.urgent = slices.DeleteFunc(p.urgent, is)
	u := t.user
	had := len(u.turns)
	if u.turns = slices.DeleteFunc(u.turns, is); had > 0 && len(u.turns) == 0 {
		p.waiting = slices.DeleteFunc(p.waiting, func(o *fetchUser) bool { return o == u })
	}
}

// grant hands out the free places. Caller holds p.mu.
func (p *fetchPool) grant() {
	give := func(t *fetchTurn) {
		t.user.active++
		p.active++
		close(t.granted)
	}
	for len(p.urgent) > 0 && p.active < p.size+p.spare {
		t := p.urgent[0]
		p.urgent = p.urgent[1:]
		give(t)
	}
	for len(p.waiting) > 0 && p.active < p.size {
		at := 0
		for i, u := range p.waiting {
			if u.active < p.waiting[at].active {
				at = i
			}
		}
		u := p.waiting[at]
		t := u.turns[0]
		u.turns = u.turns[1:]
		p.waiting = slices.Delete(p.waiting, at, at+1)
		if len(u.turns) > 0 {
			p.waiting = append(p.waiting, u)
		}
		give(t)
	}
}

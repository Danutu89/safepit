package gateway

import (
	"context"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

const (
	// reapPerNode is how many sandboxes of one node the reaper destroys at a
	// time.
	reapPerNode = 8
	// reapTotal is how many it destroys at a time on all nodes together: each
	// writes to the database that the requests of everybody use.
	reapTotal = 16
	// reapSlow is when a destroy no longer counts for reapTotal. It waits for its
	// node then, not for the database, and must not hold up the other nodes.
	reapSlow = 5 * time.Second
)

// reaping is what one reaper has under way. A round leaves out a node that is
// still busy with an earlier one, so a node on which destroys hang holds up
// itself alone and rounds don't pile up.
type reaping struct {
	mine   func() bool // whether this replica is still the one that reaps
	places chan struct{}
	wg     sync.WaitGroup
	mu     sync.Mutex
	busy   map[string]bool
}

func newReaping(mine func() bool) *reaping {
	return &reaping{mine: mine, places: make(chan struct{}, reapTotal), busy: map[string]bool{}}
}

// start runs do in the background, unless what goes by that name still runs.
// Only the one who calls wg.Wait may call it.
func (r *reaping) start(name string, do func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.busy[name] {
		return
	}
	r.busy[name] = true
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		do()
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.busy, name)
	}()
}

// each calls do for every one of list, which are of one node, and returns when
// all are done. When ctx ends or another replica reaps, it begins no more.
func (r *reaping) each(ctx context.Context, list []store.Sandbox, do func(store.Sandbox)) {
	next := make(chan store.Sandbox)
	var wg sync.WaitGroup
	for range min(reapPerNode, len(list)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sb := range next {
				r.one(ctx, sb, do)
			}
		}()
	}
	for _, sb := range list {
		next <- sb
	}
	close(next)
	wg.Wait()
}

func (r *reaping) one(ctx context.Context, sb store.Sandbox, do func(store.Sandbox)) {
	select {
	case r.places <- struct{}{}:
	case <-ctx.Done():
		return
	}
	leave := sync.OnceFunc(func() { <-r.places })
	defer leave()
	if ctx.Err() != nil || !r.mine() {
		return
	}
	defer time.AfterFunc(reapSlow, leave).Stop()
	do(sb)
}

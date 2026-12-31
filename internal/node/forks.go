package node

import (
	"context"
	"fmt"
	"sync"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// forkParallel is how many copies of one ForkMany start at a time.
const forkParallel = 4

// ForkMany makes several copies of one moment of a sandbox: all of them, or
// none. The source is copied once and held no longer than for one fork; the
// copies then start side by side.
func (n *Node) ForkMany(ctx context.Context, id string, forks []proto.NodeForkRequest) ([]proto.NodeSandbox, error) {
	if len(forks) == 0 || len(forks) > proto.MaxForks {
		return nil, publicError(fmt.Sprintf("want 1 to %d forks", proto.MaxForks))
	}
	_, saves := n.cfg.Runtime.(runtime.Saver)
	if len(forks) == 1 {
		s, err := n.ForkAs(ctx, id, forks[0])
		if err != nil {
			return nil, err
		}
		return []proto.NodeSandbox{*s}, nil
	}
	if n.forks == nil {
		return nil, errNoStore
	}
	src, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	release := onceUnlock(src)
	defer release()
	if st := src.state.get(); st == proto.StateError {
		return nil, publicError("sandbox is " + st) // it is being deleted
	}
	if len(src.auth) > 0 {
		return nil, errForkWithAuth
	}
	if err := n.refuseWhileRun(ctx, src); err != nil {
		return nil, err
	}

	// The places first, as in ForkAs.
	es := make([]*entry, 0, len(forks))
	defer func() {
		for _, e := range es {
			n.free(e)
			e.op.Unlock()
		}
	}()
	none := func(err error) ([]proto.NodeSandbox, error) {
		for _, e := range es {
			if e.state.get() != proto.StateCreating {
				continue // it failed by itself
			}
			if e.spec.ID == "" {
				n.end(e)
			} else {
				n.abandon(ctx, e)
			}
		}
		return nil, err
	}
	for _, f := range forks {
		policy := f.Egress
		if policy == nil {
			policy = clonePolicy(src.policy)
		}
		e, err := n.reserve(f.NewID, policy, src.spec.VCPUs, src.spec.MemoryMiB)
		if err != nil {
			return none(err)
		}
		e.idle = f.IdleLimits
		es = append(es, e)
	}

	spec, m := src.spec, src.manifest
	store, err := n.storeOf(ctx, src)
	if err != nil {
		return none(err)
	}
	if m == nil {
		// Under the first copy: what a crash leaves there is found with it.
		prefix := "sandboxes/" + es[0].id + "/fork/"
		if saves {
			store = n.forks
		}
		if store, err = n.passing(store, prefix); err != nil {
			return none(err)
		}
		if saves {
			m, err = n.save(ctx, src, store, prefix, runtime.SaveOptions{ForFork: true}, release)
		} else {
			m, err = n.snapshotFor(ctx, src, store, prefix)
			release()
		}
		if err != nil {
			return none(err)
		}
		defer n.cleanupPrefix(store, prefix)
	}
	// Otherwise the source is hibernated and stays locked, as in ForkAs.

	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	places := make(chan struct{}, forkParallel)
	var wg sync.WaitGroup
	for _, e := range es {
		wg.Add(1)
		go func() {
			defer wg.Done()
			places <- struct{}{}
			defer func() { <-places }()
			if sctx.Err() != nil {
				return
			}
			if err := n.startFrom(sctx, e, spec, store, m); err != nil {
				cancel(err) // the first one says why
			}
		}()
	}
	wg.Wait()
	if sctx.Err() != nil {
		return none(context.Cause(sctx))
	}
	out := make([]proto.NodeSandbox, 0, len(es))
	for _, e := range es {
		s, err := n.started(context.WithoutCancel(ctx), e)
		if err != nil {
			return none(err)
		}
		out = append(out, *s)
	}
	return out, nil
}

// onceUnlock unlocks e.op the first time it is called.
func onceUnlock(e *entry) func() { return sync.OnceFunc(e.op.Unlock) }

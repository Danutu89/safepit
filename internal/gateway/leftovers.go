package gateway

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// What deleted sandboxes left in the bucket. The node of a sandbox deletes its
// files, but one that is lost with its node has nobody who does, and a node that was
// cut off may still write after the sandbox is deleted.
//
// A node lists the sandboxes that the bucket has files of, the database says which of
// them were deleted more than leftoverGrace ago, and the node deletes the files of
// those. Nothing else is touched: one that is lost, moves or is taken by another node
// is not deleted, and one that the database doesn't know may be of another
// installation. A deleted sandbox stays deleted, so it doesn't matter where this is
// cut, how late a call arrives or how many gateways are at it: the next round finds
// what is left.

var (
	// leftoverGrace is longer than anything may still read or write the files of a
	// deleted sandbox: the copies made with forks read those of the first copy, up to
	// createTimeout. It is well under the least --history-retention, after which
	// nobody knows that the sandbox was there.
	leftoverGrace = 6 * time.Hour
	// leftoverEvery is how often the bucket is listed.
	leftoverEvery = time.Hour
)

const (
	leftoverListTimeout   = 45 * time.Second
	leftoverDeleteTimeout = 2 * time.Minute // longer than the node's own
	// leftoverFails is how many deletions in a row may fail before another node is
	// asked.
	leftoverFails = 5
)

// clearLeftoversSoon has the leftovers cleared beside the reaper, every leftoverEvery.
func (s *Server) clearLeftoversSoon(ctx context.Context, r *reaping, now time.Time) {
	if now.Sub(time.Unix(0, s.leftoversAt.Load())) < leftoverEvery {
		return
	}
	r.start("leftovers", func() {
		if s.clearLeftovers(ctx, r, now.Add(-leftoverGrace)) {
			s.leftoversAt.Store(now.UnixNano())
		}
	})
}

// clearLeftovers is one round. It returns false if there are nodes for it and none
// could list the bucket, as when they are not connected yet after a start: the next
// round of the reaper tries again.
func (s *Server) clearLeftovers(ctx context.Context, r *reaping, before time.Time) (done bool) {
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "reaper: list nodes failed", "err", err)
		return false
	}
	nodes = slices.DeleteFunc(nodes, func(n store.Node) bool {
		return n.State == "revoked" || !sharesSnapshots(n) || !nodeCan(n, proto.NodeFeatureSpaces)
	})
	// Another one each time: one may be cut off from the bucket, or have another.
	rand.Shuffle(len(nodes), func(i, j int) { nodes[i], nodes[j] = nodes[j], nodes[i] })
	done = len(nodes) == 0
	for _, n := range nodes {
		nc, err := s.resolveNode(ctx, n.ID)
		if err != nil {
			continue
		}
		cleared, listed, err := s.clearLeftoversWith(ctx, r, nc, before)
		done = done || listed
		if cleared > 0 {
			s.log.InfoContext(ctx, "reaper: deleted what sandboxes that are no more had in the bucket", "sandboxes", cleared, "node", n.ID)
		}
		if err == nil || !s.reaps(ctx, r) {
			return done
		}
		s.log.WarnContext(ctx, "reaper: what sandboxes that are no more have in the bucket is not all deleted, will retry", "node", n.ID, "err", err)
	}
	return done
}

// reaps reports whether this replica may still begin something of the reaper.
func (s *Server) reaps(ctx context.Context, r *reaping) bool {
	return ctx.Err() == nil && s.loopCtx.Err() == nil && r.mine()
}

// clearLeftoversWith has nc go through the bucket once. It returns how many
// sandboxes it cleared, whether it could list any, and an error if another node should
// try.
func (s *Server) clearLeftoversWith(ctx context.Context, r *reaping, nc *nodeConn, before time.Time) (cleared int, listed bool, err error) {
	inRow := 0
	var failed error
	for after, seen := "", map[string]bool{}; ; {
		var page proto.Spaces
		if err := s.askSpaces(ctx, nc, after, &page); err != nil {
			return cleared, listed, err
		}
		listed = true
		gone, err := s.cfg.Store.DeletedSandboxes(ctx, page.SandboxIDs, before)
		if err != nil {
			return cleared, listed, err
		}
		// Not in order: those that can't be deleted must not keep the others for ever.
		rand.Shuffle(len(gone), func(i, j int) { gone[i], gone[j] = gone[j], gone[i] })
		for _, id := range gone {
			if !s.reaps(ctx, r) {
				return cleared, listed, nil
			}
			dctx, cancel := context.WithTimeout(ctx, leftoverDeleteTimeout)
			err := nc.do(dctx, http.MethodDelete, "/internal/v1/spaces/"+url.PathEscape(id), nil, nil)
			cancel()
			if err == nil {
				cleared++
				inRow = 0
				continue
			}
			failed = fmt.Errorf("%s: %w", id, err) // the last one is enough
			if inRow++; inRow == leftoverFails {
				return cleared, listed, failed
			}
		}
		if page.Next == "" {
			return cleared, listed, failed
		}
		if seen[page.Next] {
			return cleared, listed, errors.New("the node lists the same page of its bucket again")
		}
		seen[page.Next] = true
		after = page.Next
	}
}

func (s *Server) askSpaces(ctx context.Context, nc *nodeConn, after string, out *proto.Spaces) error {
	ctx, cancel := context.WithTimeout(ctx, leftoverListTimeout)
	defer cancel()
	path := "/internal/v1/spaces"
	if after != "" {
		path += "?after=" + url.QueryEscape(after)
	}
	return nc.do(ctx, http.MethodGet, path, nil, out)
}

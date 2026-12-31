package gateway

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Nodes of an owner: machines that a customer joined, see docs/ADMIN-API.md.
// Such a node gets only what runs on it, and is believed only about that. What
// it says may be anything.

// maxStoredBytes is the most that a node can say something takes: 32 TiB. Sums
// of it don't overflow.
const maxStoredBytes = 1 << 45

// sharesSnapshots reports whether n reads and writes the snapshots in the store
// of the server. One of an owner doesn't, whatever it says.
func sharesSnapshots(n store.Node) bool { return n.SnapshotsShared && n.OwnerID == "" }

// sideFor is where a new sandbox of owner runs, or an image is imported, when
// placement is asked for. from is the snapshot that it starts from, if any: that
// one decides, as its files don't leave the side they are on.
func sideFor(owner, placement string, from *store.Snapshot, nodes []store.Node) (side, error) {
	switch placement {
	case "", proto.PlacementOwn, proto.PlacementShared:
	default:
		return "", badBody("placement must be %q or %q, or left out", proto.PlacementOwn, proto.PlacementShared)
	}
	own := func(ok func(store.Node) bool) bool {
		return owner != "" && slices.ContainsFunc(nodes, func(n store.Node) bool { return n.OwnerID == owner && n.State != "revoked" && ok(n) })
	}
	if from != nil {
		var on side
		if i := slices.IndexFunc(nodes, func(n store.Node) bool { return n.ID == from.NodeID }); i >= 0 {
			on = side(nodes[i].OwnerID)
		}
		is := proto.PlacementShared
		if on != "" {
			is = proto.PlacementOwn
		}
		if on != "" && string(on) != owner { // it takes a bug
			return "", fmt.Errorf("the snapshot %s of %s is on the node of another owner", from.ID, owner)
		}
		if cmp.Or(placement, is) != is {
			return "", &apiError{code: http.StatusConflict, msg: fmt.Sprintf("placement: the snapshot %s is on the node %s, which is %q, and snapshots don't move: leave placement out", from.Name, from.NodeID, is)}
		}
		return on, nil
	}
	switch {
	case placement == proto.PlacementShared:
		return "", nil
	case placement == proto.PlacementOwn && !own(func(store.Node) bool { return true }):
		return "", &apiError{code: http.StatusConflict, msg: "placement: this owner has no node of its own"}
	case placement == proto.PlacementOwn, own(func(n store.Node) bool { return n.State != proto.NodeClosed && time.Since(n.LastHeartbeat) <= NodeTTL }):
		return side(owner), nil
	}
	return "", nil
}

// mayAddNode refuses a join token for an owner who may have no more nodes. The
// store checks it again when a node joins.
func (s *Server) mayAddNode(ctx context.Context, owner string) error {
	if err := s.newOwner(ctx, owner); err != nil {
		return err
	}
	own, err := s.ownerOf(ctx, owner)
	if err != nil || own == nil || own.Limits.MaxNodes == nil {
		return s.ownErr(err)
	}
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return s.storeErr(err)
	}
	owned := 0
	for _, n := range nodes {
		if n.OwnerID == owner && n.State != "revoked" {
			owned++
		}
	}
	return ownerErr(own.Limits.CheckNodes(owned))
}

// errNodeTaken answers a node that wants the id of one that isn't its owner's.
func errNodeTaken(id string) error {
	return &apiError{code: http.StatusConflict, msg: "the id " + id + " is taken by a node that is not yours: join with another --id"}
}

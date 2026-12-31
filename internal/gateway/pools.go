package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Labels of nodes, and what goes by them: the pools that an owner may use, which
// Pick keeps to (scheduler.go), and emptying all the nodes of a provider.

// errOwnLabels: a machine of a customer must not get into a pool by what it says.
var errOwnLabels = errors.New("a node of an owner has no labels, as it is in no pool")

// SetNodeLabels replaces the labels of a node, for the admin API and sp node label.
func SetNodeLabels(ctx context.Context, st store.Store, id string, l proto.NodeLabels) error {
	if err := l.Check(); err != nil {
		return badBody("labels: %s", err)
	}
	err := st.SetNodeLabels(ctx, id, l)
	if errors.Is(err, store.ErrNodeOfAnother) {
		return &apiError{code: http.StatusConflict, msg: errOwnLabels.Error()}
	}
	return err
}

// NodesWith returns the nodes of the installation that have all these labels and
// are not revoked.
func NodesWith(ctx context.Context, st store.Store, l proto.NodeLabels) ([]store.Node, error) {
	if err := l.Check(); err != nil {
		return nil, err
	}
	all, err := st.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []store.Node
	for _, n := range all {
		if n.OwnerID == "" && n.State != "revoked" && n.Labels.Match(l) {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no node has the labels %s (see `sp node ls`)", l)
	}
	return out, nil
}

// AskDrainAll is AskDrain for every node with the labels l. All of them are
// cordoned before anything is asked for, and what leaves one doesn't go to another,
// also not to one that joins meanwhile.
func AskDrainAll(ctx context.Context, st store.Store, l proto.NodeLabels, q proto.DrainNodeRequest, but ...string) ([]store.MoveRequest, error) {
	nodes, err := NodesWith(ctx, st, l)
	if err != nil {
		return nil, err
	}
	if !q.Check {
		for _, n := range nodes {
			if err := st.SetNodeCordoned(ctx, n.ID, true); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
		}
	}
	var out []store.MoveRequest
	for _, n := range nodes {
		rs, err := askDrain(ctx, st, n.ID, l, q, but)
		if err != nil {
			return out, fmt.Errorf("node %s: %w", n.ID, err)
		}
		out = append(out, rs...)
	}
	return out, nil
}

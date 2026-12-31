package node

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// What sandboxes left in the bucket. A node can't tell which of them are still
// there: the gateway asks what the bucket has and says what goes
// (internal/gateway/leftovers.go).

const (
	listSpacesTimeout = 30 * time.Second
	// deleteSpaceTimeout: what is left after it goes the next time.
	deleteSpaceTimeout = 90 * time.Second
)

// errHeld refuses to delete the files of a sandbox that this node has.
var errHeld = publicError("this node has the sandbox")

func (n *Node) handleSpaces(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), listSpacesTimeout)
	defer cancel()
	out := proto.Spaces{SandboxIDs: []string{}}
	if l, ok := n.cfg.Snapshots.(snapshot.SpaceLister); ok {
		ids, next, err := l.Spaces(ctx, r.URL.Query().Get("after"))
		if err != nil {
			n.reply(w, r, nil, err)
			return
		}
		out.Next = next
		out.SandboxIDs = append(out.SandboxIDs, slices.DeleteFunc(ids, func(id string) bool { return !validRecordID(id) })...)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDeleteSpace deletes sandboxes/<id>/ and nothing else, for a sandbox that is
// no more. It does not ask why: that this node has it is reason enough not to.
func (n *Node) handleDeleteSpace(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validRecordID(id) {
		writeErr(w, http.StatusBadRequest, errors.New("not the id of a sandbox"))
		return
	}
	if n.moves.list()[id] != "" { // also one that has only a place here yet
		n.reply(w, r, nil, errMoving)
		return
	}
	if _, ok := n.get(id); ok {
		writeErr(w, http.StatusConflict, errHeld)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), deleteSpaceTimeout)
	defer cancel()
	if err := n.DeleteSnapshotPrefix(ctx, sandboxSpace(id)); err != nil {
		n.reply(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

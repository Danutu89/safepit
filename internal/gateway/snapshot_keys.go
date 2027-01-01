package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

// The keys of snapshots in a shared store (docs/design/SEALED-SNAPSHOTS.md). The
// gateway makes one for each sandbox and each named snapshot, keeps it encrypted in
// the database, and gives it to the node that needs it.

const snapshotKeyLabel = "sp snapshot key encryption v1"

// keptSnapshotKey is what the database has, encrypted: with what the key is for, so
// that a row can't be given to another sandbox.
type keptSnapshotKey struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Key  []byte `json:"key"`
}

// seals reports whether keys outlive this process: without a cluster secret nobody
// could open tomorrow what is sealed today.
func (s *Server) seals() bool { return s.snapshotKeyKey != "" && s.cfg.Store != nil }

// newSnapshotKey returns the key of a sandbox or a snapshot, and makes it if there
// is none. One that can't be decrypted is an error, and stays: another cluster
// secret may still open it.
func (s *Server) newSnapshotKey(ctx context.Context, kind, id string) (proto.SnapshotKey, error) {
	key, err := s.findSnapshotKey(ctx, kind, id)
	if err != nil || key != nil {
		return key, err
	}
	made := randomSnapshotKey()
	b, err := json.Marshal(keptSnapshotKey{kind, id, made})
	if err != nil {
		return nil, err
	}
	sealed, err := cluster.Encrypt(s.snapshotKeyKey, string(b))
	if err != nil {
		return nil, err
	}
	kept, err := s.cfg.Store.AddSnapshotKey(ctx, kind, id, sealed) // that of another replica, if it was faster
	if err != nil {
		return nil, s.storeErr(err)
	}
	return s.openSnapshotKey(kind, id, kept)
}

// findSnapshotKey returns nil for what is not sealed.
func (s *Server) findSnapshotKey(ctx context.Context, kind, id string) (proto.SnapshotKey, error) {
	kept, err := s.cfg.Store.GetSnapshotKey(ctx, kind, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, s.storeErr(err)
	}
	return s.openSnapshotKey(kind, id, kept)
}

func (s *Server) openSnapshotKey(kind, id, kept string) (proto.SnapshotKey, error) {
	var k keptSnapshotKey
	plain, err := cluster.Decrypt(s.snapshotKeyKey, kept)
	if err != nil || json.Unmarshal([]byte(plain), &k) != nil || k.Kind != kind || k.ID != id || len(k.Key) != snapshot.KeySize {
		s.log.Error("the key of a snapshot can't be decrypted: is the cluster secret another one?", "kind", kind, "id", id)
		return nil, &apiError{code: http.StatusInternalServerError, msg: "the server can't decrypt the key of the snapshot; its log says why"}
	}
	return k.Key, nil
}

func randomSnapshotKey() proto.SnapshotKey {
	key := make([]byte, snapshot.KeySize)
	rand.Read(key)
	return key
}

// sealsOn reports whether what n writes to the shared store is to be sealed.
func (s *Server) sealsOn(n store.Node) bool {
	return s.seals() && sharesSnapshots(n) && nodeCan(n, proto.NodeFeatureSealed)
}

// keyToSave is the key for a named snapshot that the node of sn is about to write,
// nil when it is to be a plain one. The row of sn is there already.
func (s *Server) keyToSave(ctx context.Context, sn store.Snapshot) (proto.SnapshotKey, error) {
	n, err := s.cfg.Store.GetNode(ctx, sn.NodeID)
	if err != nil {
		return nil, s.storeErr(err)
	}
	if !s.sealsOn(n) {
		return nil, nil
	}
	return s.newSnapshotKey(ctx, store.KeyOfSnapshot, sn.ID)
}

// transferKey is the key for a snapshot that goes from one node to others, for one
// fork. Nobody keeps it. nil if one of them is too old: then it goes as it is.
func (s *Server) transferKey(nodes ...store.Node) proto.SnapshotKey {
	if len(nodes) == 0 || slices.ContainsFunc(nodes, func(n store.Node) bool { return !s.sealsOn(n) }) {
		return nil
	}
	return randomSnapshotKey()
}

// transferKeyFor is transferKey for the nodes with these ids.
func (s *Server) transferKeyFor(ctx context.Context, ids map[string]*nodeConn) (proto.SnapshotKey, error) {
	var nodes []store.Node
	for id := range ids {
		n, err := s.cfg.Store.GetNode(ctx, id)
		if err != nil {
			return nil, s.storeErr(err)
		}
		nodes = append(nodes, n)
	}
	return s.transferKey(nodes...), nil
}

// handleSnapshotKeys is POST /internal/v1/nodes/{id}/snapshot-keys. A node gets the
// keys of the sandboxes that are its own by their row, or that a move under way
// brings to it.
func (s *Server) handleSnapshotKeys(w http.ResponseWriter, r *http.Request) {
	n, _, _, err := s.nodeAuth(r)
	if errors.Is(err, errNodeAuth) {
		err = &apiError{code: http.StatusNotFound, msg: "unknown node, register again"}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if !s.seals() {
		http.NotFound(w, r) // as a gateway that knows no keys
		return
	}
	var req proto.SnapshotKeysRequest
	if err := decodeLenient(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	if len(req.Sandboxes) > proto.MaxSnapshotKeys {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("at most %d keys at once", proto.MaxSnapshotKeys)})
		return
	}
	out := proto.SnapshotKeys{Keys: map[string]proto.SnapshotKey{}}
	for _, id := range req.Sandboxes {
		sb, err := s.cfg.Store.GetSandbox(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) || err == nil && !ownOrArriving(sb, n.ID) {
			continue
		}
		if err == nil {
			out.Keys[id], err = s.newSnapshotKey(r.Context(), store.KeyOfSandbox, id)
		}
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func ownOrArriving(sb store.Sandbox, node string) bool {
	return sb.DeletedAt == nil && node != "" && (sb.NodeID == node || sb.MoveID != "" && sb.MoveTo == node)
}

// snapshotKeysKept is how long a key outlives its sandbox or snapshot at least.
const snapshotKeysKept = time.Hour

// pruneSnapshotKeys deletes the keys that nothing needs any more. What may be left
// in the store is unreadable from then on.
func (s *Server) pruneSnapshotKeys(ctx context.Context, now time.Time) {
	if err := s.cfg.Store.PruneSnapshotKeys(ctx, now.Add(-snapshotKeysKept)); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "reaper: old snapshot keys are still there", "err", err)
	}
}

// keyOf is the key of a snapshot that readySnapshot returned, nil for a plain one
// or none.
func keyOf(sn *store.Snapshot) proto.SnapshotKey {
	if sn == nil || sn.Key == nil {
		return nil
	}
	return *sn.Key
}

// listFiles has a node list a directory of sn. A key can't be in a URL.
func listFiles(ctx context.Context, nc *nodeConn, sn store.Snapshot, path string, out any) error {
	at := "/internal/v1/snapshots/" + sn.ID + "/files"
	if key := keyOf(&sn); key != nil {
		return nc.do(ctx, http.MethodPost, at, proto.SnapshotFilesRequest{Path: path, Key: key}, out)
	}
	return nc.do(ctx, http.MethodGet, at+"?path="+url.QueryEscape(path), nil, out)
}

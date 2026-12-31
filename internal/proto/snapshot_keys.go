package proto

import "log/slog"

// SnapshotKey opens the snapshots of one sandbox, one named snapshot or the copy
// that one fork sends through the store (docs/design/SEALED-SNAPSHOTS.md). It is in
// the body of a call and nowhere else: not in a URL, and not in a log.
type SnapshotKey []byte

func (SnapshotKey) String() string       { return "(a key)" }
func (SnapshotKey) GoString() string     { return "(a key)" }
func (SnapshotKey) LogValue() slog.Value { return slog.StringValue("(a key)") }

// SnapshotKeysRequest is POST /internal/v1/nodes/{id}/snapshot-keys on the gateway:
// a node asks for the keys of sandboxes that it has, or that are moving to it.
type SnapshotKeysRequest struct {
	Sandboxes []string `json:"sandboxes"`
}

// SnapshotKeys has none for a sandbox that is not the node's.
type SnapshotKeys struct {
	Keys map[string]SnapshotKey `json:"keys"`
}

// MaxSnapshotKeys is how many one request may ask for.
const MaxSnapshotKeys = 100

// SnapshotFilesRequest is POST /internal/v1/snapshots/{id}/files on a node, the
// GET of the same for a snapshot with a key.
type SnapshotFilesRequest struct {
	Path string      `json:"path"`
	Key  SnapshotKey `json:"key"`
}

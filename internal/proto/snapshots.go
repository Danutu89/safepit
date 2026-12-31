package proto

import "time"

// Snapshot is what the public API returns for a named snapshot: the files of a
// sandbox or of an image, kept until somebody deletes them.
type Snapshot struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`           // SnapshotCreating | SnapshotReady | SnapshotError
	Error string `json:"error,omitempty"` // why it can't be used
	// RootOnly: the files without the memory. Sandboxes boot from them, and may
	// have another size.
	RootOnly bool   `json:"root_only"`
	Template string `json:"template"`
	Runtime  string `json:"runtime,omitempty"`
	// NodeID has the files. With Shared the nodes with the same store do too.
	NodeID string `json:"node_id,omitempty"`
	Shared bool   `json:"shared"`
	// SandboxID is the sandbox it was made of, or Image the image.
	SandboxID string    `json:"sandbox_id,omitempty"`
	Image     string    `json:"image,omitempty"`
	VCPUs     int       `json:"vcpus,omitempty"`
	MemoryMiB int       `json:"memory_mib,omitempty"`
	DiskMiB   int       `json:"disk_mib,omitempty"`
	SizeBytes int64     `json:"size_bytes"` // what it takes in the store
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// The states of a Snapshot.
const (
	SnapshotCreating = "creating"
	SnapshotReady    = "ready"
	SnapshotError    = "error"
)

// SaveSnapshotRequest is the body of POST /v1/sandboxes/{id}/snapshots.
type SaveSnapshotRequest struct {
	Name string `json:"name"`
	// RootOnly leaves out the memory, and with it the running programs.
	RootOnly bool `json:"root_only,omitempty"`
}

// ImportSnapshotRequest is the body of POST /v1/snapshots/import.
type ImportSnapshotRequest struct {
	// Image is what docker pull takes. Only public ones.
	Image string `json:"image"`
	Name  string `json:"name"`
	// Template gives the guest-agent, and counts as the template of the
	// sandboxes made of the snapshot. Empty = the default one.
	Template string `json:"template,omitempty"`
	// The size of the sandboxes made of it that ask for none. The files have to
	// fit in DiskMiB.
	VCPUs     int `json:"vcpus,omitempty"`
	MemoryMiB int `json:"memory_mib,omitempty"`
	DiskMiB   int `json:"disk_mib,omitempty"`
}

// RestoreRequest is the body of POST /v1/sandboxes/{id}/restore.
type RestoreRequest struct {
	Snapshot string `json:"snapshot"` // id or name
}

// MaxForks is how many copies one ForkRequest may ask for.
const MaxForks = 10

// ForkElsewhere in ForkRequest.Elsewhere: copies that don't fit on the node of
// their source go to others, through the shared snapshot store.
const ForkElsewhere = "allow"

// ForkOf is the metadata key under which every fork has the id of its source.
const ForkOf = "fork_of"

// NodeSaveRequest is POST /internal/v1/sandboxes/{id}/save on a node: write the
// named snapshot SnapshotID.
type NodeSaveRequest struct {
	SnapshotID string `json:"snapshot_id"`
	RootOnly   bool   `json:"root_only,omitempty"`
	// Key seals it, in a shared store.
	Key SnapshotKey `json:"key,omitempty"`
}

// NodeImportRequest is POST /internal/v1/snapshots/{id}/import on a node: make
// the snapshot out of an image.
type NodeImportRequest struct {
	Image    string `json:"image"`
	Template string `json:"template,omitempty"`
	DiskMiB  int    `json:"disk_mib,omitempty"` // the disk that its files have to fit in
	// Owner is the same for all the imports of an owner, and says nothing else.
	// The node shares its places between owners; older ones don't know it.
	Owner string `json:"owner,omitempty"`
	// Key seals the snapshot, in a shared store.
	Key SnapshotKey `json:"key,omitempty"`
}

// An import waits this long at most for its turn on a node, and then takes this
// long at most.
const (
	ImportWait = 30 * time.Minute
	ImportTime = 30 * time.Minute
)

// NodeSnapshot is a node's view of a named snapshot that it wrote.
type NodeSnapshot struct {
	Runtime     string `json:"runtime"`
	CPUTemplate string `json:"cpu_template,omitempty"`
	Template    string `json:"template,omitempty"`
	Shared      bool   `json:"shared"`
	RootOnly    bool   `json:"root_only"`
	VCPUs       int    `json:"vcpus,omitempty"`
	MemoryMiB   int    `json:"memory_mib,omitempty"`
	DiskMiB     int    `json:"disk_mib,omitempty"`
	SizeBytes   int64  `json:"size_bytes"`
	// Of an imported image.
	Digest string            `json:"digest,omitempty"`
	Env    map[string]string `json:"env,omitempty"`
}

// NodeInPlaceRequest is POST /internal/v1/sandboxes/{id}/restore on a node: put
// the files (and the memory) of a named snapshot in the place of the sandbox's.
type NodeInPlaceRequest struct {
	SnapshotID string `json:"snapshot_id"`
	// Key opens the snapshot, which must be sealed with it.
	Key SnapshotKey `json:"key,omitempty"`
}

// NodeForksRequest is POST /internal/v1/sandboxes/{id}/forks on a node: several
// copies of one moment of the sandbox, all of them or none.
type NodeForksRequest struct {
	Forks []NodeForkRequest `json:"forks"`
}

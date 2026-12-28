package proto

// RebuildResize is the Rebuild.Kind of a restart in a new size.
const RebuildResize = "resize"

// Size is how big a sandbox is.
type Size struct {
	VCPUs     int `json:"vcpus"`
	MemoryMiB int `json:"memory_mib"`
	DiskMiB   int `json:"disk_mib"`
}

// ResizeRequest is the body of PATCH /v1/sandboxes/{id}. What is 0 or left out
// stays as it is. More disk is there at once; the rest waits for the next start
// from the disk, which Restart does now.
type ResizeRequest struct {
	VCPUs     int `json:"vcpus,omitempty"`
	MemoryMiB int `json:"memory_mib,omitempty"`
	DiskMiB   int `json:"disk_mib,omitempty"`
	// Restart ends the programs of the sandbox and starts it again from its own
	// disk. Without a size it does that for the one that waits.
	Restart bool `json:"restart,omitempty"`
}

// The sizes a resize may ask for. A node refuses more than its machine has.
const (
	MaxVCPUs     = 32 // of a Firecracker VM
	MinMemoryMiB = 128
	MaxMemoryMiB = 1 << 20
	MinDiskMiB   = 128
	MaxDiskMiB   = 1 << 20
)

// GrowRequest is the body of POST /v1/system/grow: the disk was made this big,
// make the root filesystem fill it.
type GrowRequest struct {
	DiskBytes int64 `json:"disk_bytes"`
}

// ProcessLog are the headers of GET /v1/procs/{pid}/log. An offset counts all
// that the process ever wrote, also what its log no longer has.
const (
	HeaderLogOffset = "X-Safepit-Log-Offset" // of the first byte of the answer
	HeaderLogEnd    = "X-Safepit-Log-End"    // of the end of the log
)

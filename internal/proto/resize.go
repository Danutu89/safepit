package proto

// RebuildResize is the Rebuild.Kind of a restart in a new size.
const RebuildResize = "resize"

// Size is how big a sandbox is.
type Size struct {
	VCPUs     int `json:"vcpus"`
	MemoryMiB int `json:"memory_mib"`
	DiskMiB   int `json:"disk_mib"`
}

// UpdateSandboxRequest is the body of PATCH /v1/sandboxes/{id}: a new size, or
// a new name, end and idle time. Not both.
type UpdateSandboxRequest struct {
	ResizeRequest
	Name       *string `json:"name,omitempty" doc:"Empty: removes it"`
	TimeoutSec *int    `json:"timeout_sec,omitempty" doc:"Delete it so many seconds from now. 0: never"`
	// IdlePauseSec is IdleLimits.IdlePauseSec.
	IdlePauseSec *int `json:"idle_pause_sec,omitempty" doc:"Pause it after so long without a call. 0: as its node does. -1: never"`
}

// MaxSandboxName is the most characters that a name has.
const MaxSandboxName = 100

// ResizeRequest is a new size. What is 0 or left out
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

// These go from the gateway to the guest, for a tool of an agent that shows only
// a part of what it asks for. An older guest doesn't know them and sends it all.
const (
	// HeaderWindow, on GET /v1/files, asks for lines of a file: "from,lines,limit",
	// the first one, how many, and the most bytes that they may have. An answer
	// that has them, and not the file, has the header too: a guest.Window.
	HeaderWindow = "X-Safepit-Window"
	// HeaderLogLimit is the most bytes that GET /v1/procs/{pid}/log answers with.
	HeaderLogLimit = "X-Safepit-Log-Limit"
	// HeaderKeepOutput, on an exec with WaitMs, is how much of the two ends of
	// stdout, and of stderr, the answer needs: "head,tail", in bytes.
	HeaderKeepOutput = "X-Safepit-Keep-Output"
)

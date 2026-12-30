package proto

import "time"

// Owners, as docs/ADMIN-API.md describes them. The doc tags are the text of the
// OpenAPI document.

// Owner is what holds for all that an owner has.
type Owner struct {
	ID         string        `json:"id"`
	Limits     OwnerLimits   `json:"limits" doc:"What was set for this owner; a limit that was not is left out"`
	Default    *OwnerDefault `json:"default,omitempty" doc:"What a sandbox starts from when its request doesn't say. Not there: the default template of the server"`
	Suspension *Suspension   `json:"suspension,omitempty" doc:"Not there: the owner is not suspended"`
	InUse      *OwnerInUse   `json:"in_use,omitempty" doc:"Only in the answers about one owner, not in the list"`
	CreatedAt  time.Time     `json:"created_at"`
	UpdatedAt  time.Time     `json:"updated_at"`
}

// OwnerLimits has the fields of store.OwnerLimits.
type OwnerLimits struct {
	MaxSandboxes           *int `json:"max_sandboxes,omitempty" doc:"Live sandboxes at once, paused and hibernated ones included. Left out: --max-sandboxes-per-owner. 0: none more. -1: no limit"`
	MaxVCPUsPerSandbox     *int `json:"max_vcpus_per_sandbox,omitempty" doc:"Left out or -1: only the limits of the server"`
	MaxMemoryMiBPerSandbox *int `json:"max_memory_mib_per_sandbox,omitempty" doc:"Left out or -1: only the limits of the server"`
	MaxDiskMiBPerSandbox   *int `json:"max_disk_mib_per_sandbox,omitempty" doc:"Left out or -1: only the limits of the server"`
	MaxStorageMiB          *int `json:"max_storage_mib,omitempty" doc:"Snapshots and hibernated sandboxes as stored, and volumes at their full size, together. Left out or -1: no limit. 0: no snapshots"`
}

// OwnerDefault is a template or a snapshot, and maybe a size.
type OwnerDefault struct {
	Template string `json:"template,omitempty" doc:"Id of a template. Not together with snapshot"`
	Snapshot string `json:"snapshot,omitempty" doc:"Id or name of a ready snapshot of this owner. Answers have the id"`
	// The size of a sandbox whose request names neither a template nor a
	// snapshot, for what it leaves out.
	VCPUs     int `json:"vcpus,omitempty" doc:"With a template or a snapshot without memory. Left out: that of the template or the snapshot"`
	MemoryMiB int `json:"memory_mib,omitempty" doc:"As vcpus"`
	DiskMiB   int `json:"disk_mib,omitempty" doc:"As vcpus. Not less than the files of the snapshot need"`
}

// OwnerInUse is what counts towards the limits.
type OwnerInUse struct {
	Sandboxes     int   `json:"sandboxes" doc:"As max_sandboxes counts them: without lost ones and those in the queue"`
	Queued        int   `json:"queued" doc:"Sandboxes that wait for a free place"`
	SnapshotBytes int64 `json:"snapshot_bytes"`
	AsleepBytes   int64 `json:"asleep_bytes" doc:"What hibernated sandboxes take, as their nodes last said"`
	VolumeBytes   int64 `json:"volume_bytes" doc:"The volumes, at their full size"`
}

// The states of a Suspension.
const (
	SuspensionApplying = "applying"
	SuspensionApplied  = "applied"
)

// Suspension is how far the suspension of an owner is.
type Suspension struct {
	Reason  string    `json:"reason" doc:"The owner's clients see it"`
	Since   time.Time `json:"since"`
	State   string    `json:"state" enum:"applying,applied" doc:"applied: every sandbox is asleep"`
	Pending []string  `json:"pending" doc:"Sandboxes not known to be asleep yet, at most 100: their node is not connected, or is at it"`
}

// UpdateOwnerRequest is the body of PATCH /admin/v1/owners/{owner}.
type UpdateOwnerRequest struct {
	Limits  *OwnerLimits  `json:"limits,omitempty" doc:"Replaces all of them. {} removes them"`
	Default *OwnerDefault `json:"default,omitempty" doc:"{} removes it"`
}

// SuspendRequest is the body of PUT /admin/v1/owners/{owner}/suspension.
type SuspendRequest struct {
	Reason string `json:"reason" doc:"1 to 500 bytes. The owner's clients see it"`
}

// MeOwner is what holds for all the keys of the owner, for its clients.
type MeOwner struct {
	Limits    OwnerLimits   `json:"limits"`
	Default   *OwnerDefault `json:"default,omitempty"`
	InUse     *OwnerInUse   `json:"in_use,omitempty" doc:"Not there for a key with a policy"`
	Suspended *MeSuspended  `json:"suspended,omitempty"`
}

// MeSuspended is why nothing works.
type MeSuspended struct {
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

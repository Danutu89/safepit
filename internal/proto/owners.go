package proto

import "time"

// Owners, as docs/ADMIN-API.md describes them. The doc tags are the text of the
// OpenAPI document.

// Owner is what holds for all that an owner has.
type Owner struct {
	ID            string         `json:"id"`
	Limits        OwnerLimits    `json:"limits" doc:"What was set for this owner; a limit that was not is left out"`
	Default       *OwnerDefault  `json:"default,omitempty" doc:"What a sandbox starts from when its request doesn't say. Not there: the default template of the server"`
	Pools         *OwnerPools    `json:"pools,omitempty" doc:"Which nodes its sandboxes go to, by their labels. Not there: any node of the installation"`
	StartsBlocked *StartsBlocked `json:"starts_blocked,omitempty" doc:"Not there: the owner may start sandboxes"`
	CPULimited    *CPULimited    `json:"cpu_limited,omitempty" doc:"Since when and until when every sandbox has 1 vCPU, after one used too much for too long"`
	Suspension    *Suspension    `json:"suspension,omitempty" doc:"Not there: the owner is not suspended"`
	InUse         *OwnerInUse    `json:"in_use,omitempty" doc:"Only in the answers about one owner, not in the list"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
}

// OwnerLimits has the fields of store.OwnerLimits.
type OwnerLimits struct {
	MaxSandboxes           *int         `json:"max_sandboxes,omitempty" doc:"Live sandboxes at once, paused and hibernated ones included. Left out: --max-sandboxes-per-owner. 0: none more. -1: no limit"`
	MaxOwnSandboxes        *int         `json:"max_own_sandboxes,omitempty" doc:"Those of them on nodes of its own, which max_sandboxes then doesn't count. 0: none more. -1: no limit. Left out: max_sandboxes counts them too"`
	MaxVCPUsPerSandbox     *int         `json:"max_vcpus_per_sandbox,omitempty" doc:"Left out or -1: only the limits of the server"`
	MaxMemoryMiBPerSandbox *int         `json:"max_memory_mib_per_sandbox,omitempty" doc:"Left out or -1: only the limits of the server"`
	MaxDiskMiBPerSandbox   *int         `json:"max_disk_mib_per_sandbox,omitempty" doc:"Left out or -1: only the limits of the server"`
	MaxStorageMiB          *int         `json:"max_storage_mib,omitempty" doc:"Snapshots and hibernated sandboxes together, as stored. Left out or -1: no limit. 0: no snapshots"`
	MaxSnapshots           *int         `json:"max_snapshots,omitempty" doc:"Snapshots, also those being made. Left out: 100. -1: no limit"`
	MaxRequests            *int         `json:"max_requests,omitempty" doc:"Requests to the sandboxes at the same moment. Left out or -1: no limit"`
	MaxNodes               *int         `json:"max_nodes,omitempty" doc:"Nodes of its own, revoked ones left out. 0: none. Left out or -1: no limit"`
	MaxStarts              *StartLimits `json:"max_starts,omitempty" doc:"Creates and forks. Left out: no limit"`
	IdlePause              *IdlePause   `json:"idle_pause,omitempty" doc:"After how long an idle sandbox is paused. Left out: whatever it asks for, or its node does"`
	MaxRun                 *MaxRun      `json:"max_run,omitempty" doc:"How long a sandbox runs until it is paused. Left out: no limit"`
	CPU                    string       `json:"cpu,omitempty" doc:"shared: a sandbox that takes too much gets fewer vCPUs for a while. Left out: each keeps its own"`
	EgressRate             *EgressRate  `json:"egress_rate,omitempty" doc:"How fast data leaves a sandbox. Left out: no limit"`
	OwnNodesRate           *EgressRate  `json:"own_nodes_rate,omitempty" doc:"How fast data passes through the server to and from the nodes of the owner, all of them and both ways together. Left out: no limit"`
}

// The least and the most of an EgressRate.
const (
	MinEgressRate  = 1 << 10
	MaxEgressBytes = 1 << 50
)

// EgressRate is a bucket: for all that leaves one sandbox (egress_rate), or for
// all that the server carries for the nodes of an owner (own_nodes_rate).
type EgressRate struct {
	BytesPerSec int64 `json:"bytes_per_sec" doc:"Once burst_bytes are used up, which come back as fast. At least 1024"`
	BurstBytes  int64 `json:"burst_bytes" doc:"At full speed"`
}

// StartLimits is how many sandboxes an owner may start in a time.
type StartLimits struct {
	Minute *int `json:"minute,omitempty" doc:"In the last 60 seconds. Left out or -1: no limit"`
	Hour   *int `json:"hour,omitempty" doc:"In the last 60 minutes. Left out or -1: no limit"`
	Day    *int `json:"day,omitempty" doc:"In the day, in UTC. Left out or -1: no limit"`
}

// IdlePause bounds IdleLimits.IdlePauseSec.
type IdlePause struct {
	MinSec     int  `json:"min_sec,omitempty" doc:"The least"`
	MaxSec     int  `json:"max_sec,omitempty" doc:"The most. Needed without can_disable"`
	CanDisable bool `json:"can_disable" doc:"A sandbox may ask for -1: never"`
}

// Hold brings the seconds that a sandbox has within p, which can be nil: 0 and
// less are never.
func (p *IdlePause) Hold(sec int) int {
	if p == nil {
		return max(sec, 0)
	}
	if sec <= 0 {
		if p.CanDisable {
			return 0
		}
		return p.MaxSec
	}
	if p.MaxSec > 0 {
		sec = min(sec, p.MaxSec)
	}
	return max(sec, p.MinSec)
}

// MaxRun is how long a sandbox runs, from when it was made, woken or resumed.
type MaxRun struct {
	StartSec int `json:"start_sec" doc:"From then on, and from each call"`
	MostSec  int `json:"most_sec" doc:"From then on, however often it is called"`
}

// StartsInUse is what counts towards StartLimits.
type StartsInUse struct {
	Minute int `json:"minute"`
	Hour   int `json:"hour"`
	Day    int `json:"day"`
}

// StartsBlocked is why an owner may start no sandbox, in the words of whoever
// runs the server.
type StartsBlocked struct {
	Code    string `json:"code,omitempty" doc:"Of the errors: 1 to 50 of a-z, 0-9 and _, a letter first. Not one of Safepit"`
	Message string `json:"message,omitempty" doc:"1 to 500 bytes on one line. The owner's clients see it"`
	URL     string `json:"url,omitempty" doc:"Where the owner can change it; https"`
}

// CPUShared is OwnerLimits.CPU of an owner whose sandboxes can lose vCPUs.
const CPUShared = "shared"

// Why a sandbox has fewer vCPUs (CPULimit.Reason).
const (
	CPUBusyServer  = "busy_server"
	CPUConstantUse = "constant_use"
)

// MaxCPULimited is as long as a node may have a CPULimited be.
const MaxCPULimited = 7 * 24 * time.Hour

// CPULimited is while the sandboxes of an owner have 1 vCPU each.
type CPULimited struct {
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
}

// CPULimit is why a sandbox has fewer vCPUs than its size says, and how many.
type CPULimit struct {
	VCPUs  float64   `json:"vcpus"`
	Reason string    `json:"reason" enum:"busy_server,constant_use" doc:"busy_server: its node had no CPU to spare. constant_use: a sandbox of the owner used all it had for an hour"`
	Since  time.Time `json:"since"`
	Until  time.Time `json:"until" doc:"At the latest"`
}

// CPUGuard is there for an owner with CPUShared.
type CPUGuard struct {
	// Limited is the CPULimited of the owner, also when it is over.
	Limited *CPULimited `json:"limited,omitempty"`
	// Lifted is when somebody ended one by hand. What was used before doesn't
	// count any more.
	Lifted *time.Time `json:"lifted,omitempty"`
}

// NodeGuard is what a node has to know of a sandbox and its owner. It is the
// body of PUT /internal/v1/sandboxes/{id}/guard, and says all there is: what is
// left out doesn't hold any more.
type NodeGuard struct {
	// NoStart: nothing wakes the sandbox.
	NoStart *StartsBlocked `json:"no_start,omitempty"`
	// IdlePauseSec is that of the sandbox, not of its owner. nil: as the node
	// knows it.
	IdlePauseSec *int        `json:"idle_pause_sec,omitempty"`
	IdlePause    *IdlePause  `json:"idle_pause,omitempty"`
	MaxRun       *MaxRun     `json:"max_run,omitempty"`
	CPU          *CPUGuard   `json:"cpu,omitempty"`
	Egress       *EgressRate `json:"egress_rate,omitempty"`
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
	Sandboxes     int          `json:"sandboxes" doc:"As max_sandboxes counts them: without lost ones and those in the queue"`
	OwnSandboxes  *int         `json:"own_sandboxes,omitempty" doc:"As max_own_sandboxes counts them. Only with that limit, and sandboxes is then without them"`
	Queued        int          `json:"queued" doc:"Sandboxes that wait for a free place"`
	Snapshots     int          `json:"snapshots" doc:"As max_snapshots counts them"`
	SnapshotBytes int64        `json:"snapshot_bytes"`
	AsleepBytes   int64        `json:"asleep_bytes" doc:"What hibernated sandboxes take, as their nodes last said"`
	Starts        *StartsInUse `json:"starts,omitempty" doc:"Only with max_starts"`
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
	Limits        *OwnerLimits   `json:"limits,omitempty" doc:"Replaces all of them. {} removes them"`
	Default       *OwnerDefault  `json:"default,omitempty" doc:"{} removes it"`
	Pools         *OwnerPools    `json:"pools,omitempty" doc:"Replaces all of it, for what is started from then on. {} removes it"`
	StartsBlocked *StartsBlocked `json:"starts_blocked,omitempty" doc:"Refuses whatever would start a sandbox. {} ends that"`
}

// SuspendRequest is the body of PUT /admin/v1/owners/{owner}/suspension.
type SuspendRequest struct {
	Reason string `json:"reason" doc:"1 to 500 bytes. The owner's clients see it"`
}

// MeOwner is what holds for all the keys of the owner, for its clients.
type MeOwner struct {
	Limits        OwnerLimits    `json:"limits"`
	Default       *OwnerDefault  `json:"default,omitempty"`
	InUse         *OwnerInUse    `json:"in_use,omitempty" doc:"Not there for a key with a policy"`
	Suspended     *MeSuspended   `json:"suspended,omitempty"`
	StartsBlocked *StartsBlocked `json:"starts_blocked,omitempty" doc:"Why no sandbox can be started now"`
	CPULimited    *CPULimited    `json:"cpu_limited,omitempty" doc:"While every sandbox has 1 vCPU"`
}

// MeSuspended is why nothing works.
type MeSuspended struct {
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

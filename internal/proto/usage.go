package proto

import "time"

// Usage, as docs/ADMIN-API.md describes it. The doc tags are the text of the
// OpenAPI document.

// Usage is the answer of GET /admin/v1/usage.
type Usage struct {
	From         time.Time   `json:"from"`
	To           time.Time   `json:"to"`
	Final        bool        `json:"final" doc:"The same question will always have this answer"`
	FinalBefore  time.Time   `json:"final_before" doc:"Usage of the hours before this moment doesn't change any more"`
	Items        []UsageItem `json:"items"`
	UnmeteredIDs []string    `json:"unmetered_nodes" doc:"Nodes that are too old to count, with live sandboxes now"`
}

// UsageItem is the sum for one owner, sandbox or time.
type UsageItem struct {
	OwnerID        string     `json:"owner_id"`
	SandboxID      string     `json:"sandbox_id,omitempty" doc:"With by=sandbox"`
	OwnNode        bool       `json:"own_node,omitempty" doc:"true: on nodes of the owner itself, which are never in one item with the others"`
	Start          *time.Time `json:"start,omitempty" doc:"Of the hour or the UTC day, with by=hour or by=day"`
	ActiveMs       int64      `json:"active_ms" doc:"How long sandboxes ran, together"`
	VCPUMs         int64      `json:"vcpu_ms" doc:"active_ms times the vCPUs that each one had"`
	MemoryMiBSec   int64      `json:"memory_mib_sec" doc:"Active seconds times the MiB of memory that each one had, rounded down"`
	DiskMiBSec     int64      `json:"disk_mib_sec" doc:"The MiB chosen for each disk times the seconds that the sandbox existed, also asleep, rounded down"`
	EgressBytesIn  int64      `json:"egress_bytes_in"`
	EgressBytesOut int64      `json:"egress_bytes_out"`
}

// SandboxUsage is how much one sandbox used in all.
type SandboxUsage struct {
	ActiveMs       int64     `json:"active_ms" doc:"How long it ran since it was made"`
	EgressBytesIn  int64     `json:"egress_bytes_in"`
	EgressBytesOut int64     `json:"egress_bytes_out"`
	AsOf           time.Time `json:"as_of" doc:"The last heartbeat of its node that counted it"`
}

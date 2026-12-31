package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// Owner is what whoever runs the server decided about one owner. An owner with
// keys or sandboxes and no row is one about which nothing was decided.
type Owner struct {
	ID     string      `json:"id"`
	Limits OwnerLimits `json:"limits"`
	// DefaultTemplate or DefaultSnapshot, an id, is what a sandbox starts from
	// when its request doesn't say.
	DefaultTemplate string `json:"default_template,omitempty"`
	DefaultSnapshot string `json:"default_snapshot,omitempty"`
	DefaultSize     Size   `json:"default_size,omitzero"`
	// Pools is which nodes its sandboxes go to, nil for any.
	Pools *proto.OwnerPools `json:"pools,omitempty"`
	// StartsBlocked is why the owner may start no sandbox.
	StartsBlocked *proto.StartsBlocked `json:"starts_blocked,omitempty"`
	// CPU is nil unless Limits.CPU is proto.CPUShared and something happened.
	CPU        *proto.CPUGuard `json:"cpu,omitempty"`
	Suspension *Suspension     `json:"suspension,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

// Suspension is why and since when an owner is suspended.
type Suspension struct {
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

// NoLimit is an OwnerLimits field that allows any number.
const NoLimit = -1

// OwnerLimits are the limits of one owner; nil is one that was not set.
type OwnerLimits struct {
	MaxSandboxes           *int               `json:"max_sandboxes,omitempty"`
	MaxOwnSandboxes        *int               `json:"max_own_sandboxes,omitempty"`
	MaxVCPUsPerSandbox     *int               `json:"max_vcpus_per_sandbox,omitempty"`
	MaxMemoryMiBPerSandbox *int               `json:"max_memory_mib_per_sandbox,omitempty"`
	MaxDiskMiBPerSandbox   *int               `json:"max_disk_mib_per_sandbox,omitempty"`
	MaxStorageMiB          *int               `json:"max_storage_mib,omitempty"`
	MaxSnapshots           *int               `json:"max_snapshots,omitempty"`
	MaxRequests            *int               `json:"max_requests,omitempty"`
	MaxNodes               *int               `json:"max_nodes,omitempty"`
	MaxStarts              *proto.StartLimits `json:"max_starts,omitempty"`
	IdlePause              *proto.IdlePause   `json:"idle_pause,omitempty"`
	MaxRun                 *proto.MaxRun      `json:"max_run,omitempty"`
	CPU                    string             `json:"cpu,omitempty"`
	EgressRate             *proto.EgressRate  `json:"egress_rate,omitempty"`
	OwnNodesRate           *proto.EgressRate  `json:"own_nodes_rate,omitempty"`
}

// The names of the limits, as in the JSON of OwnerLimits.
const (
	LimitSandboxes = "max_sandboxes"
	// LimitOwnSandboxes is for those of its sandboxes that are on its own nodes.
	LimitOwnSandboxes = "max_own_sandboxes"
	LimitVCPUs        = "max_vcpus_per_sandbox"
	LimitMemory       = "max_memory_mib_per_sandbox"
	LimitDisk         = "max_disk_mib_per_sandbox"
	LimitStorage      = "max_storage_mib"
)

// Limited is the value of a limit, and whether there is one.
func Limited(l *int) (int, bool) {
	if l == nil || *l < 0 {
		return 0, false
	}
	return *l, true
}

// sandboxes is how many there may be when the server allows flag (0 = any).
func (l OwnerLimits) sandboxes(flag int) (int, bool) {
	if l.MaxSandboxes != nil {
		return Limited(l.MaxSandboxes)
	}
	return flag, flag > 0
}

// CheckSize returns the *LimitError of the first limit that a sandbox of this
// size is over. A size of 0 is not known, and is not checked.
func (l OwnerLimits) CheckSize(vcpus, memoryMiB, diskMiB int) error {
	for _, c := range []struct {
		name  string
		limit *int
		asked int
	}{
		{LimitVCPUs, l.MaxVCPUsPerSandbox, vcpus},
		{LimitMemory, l.MaxMemoryMiBPerSandbox, memoryMiB},
		{LimitDisk, l.MaxDiskMiBPerSandbox, diskMiB},
	} {
		if most, ok := Limited(c.limit); ok && c.asked > most {
			return &LimitError{Name: c.name, Max: int64(most), Asked: int64(c.asked)}
		}
	}
	return nil
}

// checkStorage is for a sandbox, which may need storage some day.
func (l OwnerLimits) checkStorage(used int64) error {
	most, ok := Limited(l.MaxStorageMiB)
	if !ok || used == 0 || used < int64(most)<<20 {
		return nil
	}
	return &LimitError{Name: LimitStorage, Max: int64(most), Used: mib(used)}
}

// checkNewSnapshot is for a snapshot, whose size nobody knows yet.
func (l OwnerLimits) checkNewSnapshot(used int64) error {
	most, ok := Limited(l.MaxStorageMiB)
	if !ok || used < int64(most)<<20 {
		return nil
	}
	return &LimitError{Name: LimitStorage, Max: int64(most), Used: mib(used)}
}

// checkSnapshot is for one that is done, beside what else there is.
func (l OwnerLimits) checkSnapshot(sn Snapshot, others int64) error {
	if sn.Image != "" { // the disk of any other is that of a sandbox
		if err := l.CheckSize(0, 0, sn.DiskMiB); err != nil {
			return err
		}
	}
	most, ok := Limited(l.MaxStorageMiB)
	if !ok || others+sn.SizeBytes <= int64(most)<<20 {
		return nil
	}
	return &LimitError{Name: LimitStorage, Max: int64(most), Used: mib(others), Asked: mib(sn.SizeBytes)}
}

// failed is sn, which is over a limit, as its record says it: without files.
func (sn Snapshot) failed(over error) Snapshot {
	sn.State, sn.Error, sn.SizeBytes = "error", over.Error(), 0
	return sn
}

// mib rounds up: 1 byte over a limit doesn't read as the limit itself.
func mib(n int64) int64 { return (n + 1<<20 - 1) >> 20 }

// LimitError says which limit of the owner is reached. Those of one sandbox have
// Asked. The storage has Used, and Asked for a snapshot that doesn't fit. Those
// of starts have both, and RetryAfter, which is 0 when waiting doesn't help.
type LimitError struct {
	Name             string
	Max, Asked, Used int64
	RetryAfter       time.Duration
}

func (e *LimitError) Error() string {
	switch e.Name {
	case LimitVCPUs:
		return fmt.Sprintf("%d vCPUs is more than the %d that a sandbox of this owner may have", e.Asked, e.Max)
	case LimitMemory:
		return fmt.Sprintf("%d MiB of memory is more than the %d that a sandbox of this owner may have", e.Asked, e.Max)
	case LimitDisk:
		return fmt.Sprintf("a disk of %d MiB is more than the %d that a sandbox of this owner may have", e.Asked, e.Max)
	}
	switch e.Name {
	case LimitIdlePauseMin:
		return fmt.Sprintf("idle_pause_sec must be at least %d for a sandbox of this owner", e.Max)
	case LimitIdlePauseMax:
		return fmt.Sprintf("idle_pause_sec must be from 1 to %d for a sandbox of this owner, or 0", e.Max)
	case LimitSnapshots:
		return fmt.Sprintf("there are %d snapshots, and this owner may have %d: delete some", e.Used, e.Max)
	case LimitStartsMinute, LimitStartsHour, LimitStartsDay:
		return startsText(e)
	case LimitNodes:
		return fmt.Sprintf("there are %d nodes of this owner, and it may have %d: revoke some", e.Used, e.Max)
	case LimitRequests:
		return fmt.Sprintf("%d requests of this owner are open at this moment, which is the most there can be: try again when one has ended", e.Max)
	}
	if e.Name == LimitQueued {
		return fmt.Sprintf("%d sandboxes of this owner wait for a free place already, which is the most there can be", e.Used)
	}
	if e.Asked > 0 {
		return fmt.Sprintf("this takes %d MiB, and with the %d MiB of other snapshots and hibernated sandboxes that is more than the %d that this owner may have", e.Asked, e.Used, e.Max)
	}
	return fmt.Sprintf("snapshots and hibernated sandboxes take %d MiB of the %d that this owner may have: delete some", e.Used, e.Max)
}

// SuspendedError is returned for what a suspended owner may not do.
type SuspendedError struct{ Reason string }

func (e *SuspendedError) Error() string { return "this owner is suspended: " + e.Reason }

func (o *Owner) checkSuspended() error {
	if o != nil && o.Suspension != nil {
		return &SuspendedError{Reason: o.Suspension.Reason}
	}
	return nil
}

// Is has errors.Is find ErrTooManySnapshots.
func (e *LimitError) Is(target error) bool {
	return target == ErrTooManySnapshots && e.Name == LimitSnapshots
}

// OwnerChange is what SetOwner changes; nil leaves it.
type OwnerChange struct {
	Limits *OwnerLimits
	// Default replaces both. Its snapshot must be a ready one of the owner.
	Default *OwnerDefault
	// StartsBlocked with nothing in it ends that.
	StartsBlocked *proto.StartsBlocked
	// Pools with nothing in it ends the rule.
	Pools *proto.OwnerPools
}

// OwnerDefault is Owner.DefaultTemplate or Owner.DefaultSnapshot, with
// Owner.DefaultSize.
type OwnerDefault struct {
	Template, Snapshot string
	Size               Size
}

// Size is how big a sandbox is; what is 0 is not said.
type Size struct {
	VCPUs     int `json:"vcpus,omitempty"`
	MemoryMiB int `json:"memory_mib,omitempty"`
	DiskMiB   int `json:"disk_mib,omitempty"`
}

// OwnerUse is what an owner has.
type OwnerUse struct {
	Sandboxes     int // without lost ones
	Queued        int // waiting for a place
	Snapshots     int
	SnapshotBytes int64
	AsleepBytes   int64 // hibernated sandboxes, as their nodes last said
}

func (u OwnerUse) storage() int64 { return u.SnapshotBytes + u.AsleepBytes }

// OwnerPage asks for owners by id, those after After.
type OwnerPage struct {
	After     string
	Limit     int
	Suspended *bool
}

// The marks that a sandbox has while its node knows of the suspension of its
// owner (Sandbox.Suspended), by what has to be done when it ends.
const (
	SuspendedOnNode = "node"   // the node knows what a suspension is
	SuspendedPaused = "paused" // an older node, told to pause it
	SuspendedLeft   = "left"   // an older node, where it was paused by a client
)

// OwnerStore has what holds for all the keys and sandboxes of an owner. Limits
// and suspensions are checked where something is made, in the transaction that
// makes it: CreateSandboxesWithQuota, CreateSnapshot and FinishSnapshot.
type OwnerStore interface {
	// GetOwner returns ErrNotFound for one without a row, a key or a sandbox.
	GetOwner(ctx context.Context, id string) (Owner, error)
	ListOwners(ctx context.Context, p OwnerPage) ([]Owner, error)
	// SetOwner makes the owner if there is none. ErrConflict: the snapshot of
	// the default isn't there, or isn't ready.
	SetOwner(ctx context.Context, id string, ch OwnerChange) (Owner, error)
	// SuspendOwner makes the owner if there is none. One that is suspended
	// keeps its Since.
	SuspendOwner(ctx context.Context, id, reason string, at time.Time) (Owner, error)
	// ResumeOwner ends the suspension and moves the ExpiresAt of the owner's
	// sandboxes by as long as it took.
	ResumeOwner(ctx context.Context, id string, at time.Time) (Owner, error)
	UseOfOwner(ctx context.Context, id string) (OwnerUse, error)
	// OwnSandboxes is how many of OwnerUse.Sandboxes are on nodes of the owner.
	OwnSandboxes(ctx context.Context, id string) (int, error)
	// TrafficRates returns the OwnNodesRate of those of owners that have one.
	TrafficRates(ctx context.Context, owners []string) (map[string]proto.EgressRate, error)
	// TakeTraffic takes n bytes, or gives back -n, from the bucket that an owner
	// with the rate r has for the traffic of its own nodes, and returns what is
	// left in it at now: less than nothing is what has to come back first.
	TakeTraffic(ctx context.Context, owner string, n int64, r proto.EgressRate, now time.Time) (left int64, err error)
	// SuspendedOwners are the ids of all.
	SuspendedOwners(ctx context.Context) ([]string, error)
	// ListUnsettled returns the live sandboxes whose Suspended doesn't say what
	// their owner is: those that a node has to be told about.
	ListUnsettled(ctx context.Context) ([]Sandbox, error)
	// PendingSuspended returns up to limit ids of an owner's sandboxes that no
	// node was told about.
	PendingSuspended(ctx context.Context, ownerID string, limit int) ([]string, error)
	// MarkSuspended sets Suspended of a live sandbox on that node from old to
	// mark. ErrConflict: it isn't that, or is on another node.
	MarkSuspended(ctx context.Context, id, nodeID, old, mark string) error

	// SetSandboxSize notes the size of a live sandbox.
	SetSandboxSize(ctx context.Context, id string, vcpus, memoryMiB, diskMiB int) error
	// SetSandboxExpiry changes when a live sandbox ends; nil is never.
	SetSandboxExpiry(ctx context.Context, id string, at *time.Time) error
	// SetStoredBytes notes what the hibernated sandboxes of a node take; those
	// that are not in it take nothing.
	SetStoredBytes(ctx context.Context, nodeID string, bytes map[string]int64) error
}

// settled reports whether s has the mark that its owner calls for.
func (s Sandbox) settled() bool {
	return s.State == "lost" || s.State == "error" || (s.OwnerSuspendedAt != nil) == (s.Suspended != "")
}

// ---- memory ----

// owner returns the row of id, or nil. The caller holds m.mu.
func (m *Memory) owner(id string) *Owner {
	if o, ok := m.data.Owners[id]; ok {
		return &o
	}
	return nil
}

// withOwner fills in what a sandbox has from its owner. The caller holds m.mu.
func (m *Memory) withOwner(s Sandbox) Sandbox {
	s.OwnerSuspendedAt = nil
	if o := m.owner(s.OwnerID); o != nil && o.Suspension != nil {
		at := o.Suspension.Since
		s.OwnerSuspendedAt = &at
	}
	return s
}

// anyOwner is owner, also for one that only has keys or sandboxes.
func (m *Memory) anyOwner(id string) *Owner {
	if o := m.owner(id); o != nil {
		return o
	}
	var first time.Time
	seen := func(at time.Time) {
		if first.IsZero() || at.Before(first) {
			first = at
		}
	}
	found := false
	for _, k := range m.data.APIKeys {
		if k.OwnerID == id {
			found = true
			seen(k.CreatedAt)
		}
	}
	for _, s := range m.data.Sandboxes {
		if s.OwnerID == id && s.DeletedAt == nil {
			found = true
			seen(s.CreatedAt)
		}
	}
	if !found {
		return nil
	}
	return &Owner{ID: id, CreatedAt: first, UpdatedAt: first}
}

func (m *Memory) GetOwner(ctx context.Context, id string) (Owner, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if o := m.anyOwner(id); o != nil {
		return *o, nil
	}
	return Owner{}, ErrNotFound
}

func (m *Memory) ListOwners(ctx context.Context, p OwnerPage) ([]Owner, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := map[string]bool{}
	for id := range m.data.Owners {
		ids[id] = true
	}
	for _, k := range m.data.APIKeys {
		ids[k.OwnerID] = true
	}
	for _, s := range m.data.Sandboxes {
		if s.DeletedAt == nil {
			ids[s.OwnerID] = true
		}
	}
	out := []Owner{}
	for id := range ids {
		if o := m.anyOwner(id); id > p.After && (p.Suspended == nil || *p.Suspended == (o.Suspension != nil)) {
			out = append(out, *o)
		}
	}
	slices.SortFunc(out, func(a, b Owner) int { return cmp.Compare(a.ID, b.ID) })
	return out[:min(len(out), p.Limit)], nil
}

// changeOwner writes what change makes of the owner id. The caller holds m.mu.
func (m *Memory) changeOwner(id string, at time.Time, change func(*Owner) error) (Owner, error) {
	o := m.anyOwner(id)
	if o == nil {
		o = &Owner{ID: id, CreatedAt: at}
	}
	if err := change(o); err != nil {
		return Owner{}, err
	}
	if before := m.owner(id); guardText(before.Guard()) != guardText(o.Guard()) {
		for sid, s := range m.data.Sandboxes {
			if s.OwnerID == id && s.DeletedAt == nil {
				s.GuardDue = true
				m.data.Sandboxes[sid] = s
			}
		}
	}
	o.UpdatedAt = at
	if m.data.Owners == nil {
		m.data.Owners = map[string]Owner{}
	}
	m.data.Owners[id] = *o
	return *o, m.persist()
}

func (o *Owner) apply(ch OwnerChange) {
	if ch.Limits != nil {
		if o.Limits = *ch.Limits; o.Limits.CPU == "" {
			o.CPU = nil
		}
	}
	if ch.Default != nil {
		o.DefaultTemplate, o.DefaultSnapshot, o.DefaultSize = ch.Default.Template, ch.Default.Snapshot, ch.Default.Size
	}
	if ch.StartsBlocked != nil {
		o.StartsBlocked = blockedOr(*ch.StartsBlocked)
	}
	if ch.Pools != nil {
		o.Pools = nil
		if len(ch.Pools.Allow)+len(ch.Pools.Prefer) > 0 {
			o.Pools = ch.Pools
		}
	}
}

func (m *Memory) SetOwner(ctx context.Context, id string, ch OwnerChange) (Owner, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.changeOwner(id, time.Now().UTC(), func(o *Owner) error {
		if ch.Default != nil && ch.Default.Snapshot != "" && !slices.ContainsFunc(m.data.Snapshots, func(sn Snapshot) bool {
			return sn.OwnerID == id && sn.ID == ch.Default.Snapshot && sn.State == "ready"
		}) {
			return ErrConflict
		}
		o.apply(ch)
		return nil
	})
}

func (o *Owner) suspend(reason string, at time.Time) {
	since := at.UTC()
	if o.Suspension != nil {
		since = o.Suspension.Since
	}
	o.Suspension = &Suspension{Reason: reason, Since: since}
}

func (m *Memory) SuspendOwner(ctx context.Context, id, reason string, at time.Time) (Owner, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.changeOwner(id, at.UTC(), func(o *Owner) error {
		o.suspend(reason, at)
		return nil
	})
}

func (m *Memory) ResumeOwner(ctx context.Context, id string, at time.Time) (Owner, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o := m.anyOwner(id); o == nil {
		return Owner{}, ErrNotFound
	} else if o.Suspension == nil {
		return *o, nil
	}
	return m.changeOwner(id, at.UTC(), func(o *Owner) error {
		took := max(at.Sub(o.Suspension.Since), 0)
		for sid, s := range m.data.Sandboxes {
			if s.OwnerID == id && s.DeletedAt == nil && s.ExpiresAt != nil && s.State != "error" {
				end := s.ExpiresAt.Add(took)
				s.ExpiresAt = &end
				m.data.Sandboxes[sid] = s
			}
		}
		for wid, w := range m.data.Queue {
			if w.Sandbox.OwnerID == id {
				w.ExpiresAt = w.ExpiresAt.Add(took)
				m.data.Queue[wid] = w
			}
		}
		o.Suspension = nil
		return nil
	})
}

func (m *Memory) UseOfOwner(ctx context.Context, id string) (OwnerUse, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.useOfOwner(id), nil
}

func (m *Memory) useOfOwner(id string) (u OwnerUse) {
	for _, w := range m.data.Queue {
		if w.Sandbox.OwnerID == id && !w.Placed {
			u.Queued++
		}
	}
	for _, s := range m.data.Sandboxes {
		if s.OwnerID != id || s.DeletedAt != nil {
			continue
		}
		if s.State != "lost" {
			u.Sandboxes++
		}
		u.AsleepBytes += s.StoredBytes
	}
	for _, sn := range m.data.Snapshots {
		if sn.OwnerID == id {
			u.Snapshots++
			u.SnapshotBytes += sn.SizeBytes
		}
	}
	return u
}

func (m *Memory) SuspendedOwners(ctx context.Context) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for id, o := range m.data.Owners {
		if o.Suspension != nil {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (m *Memory) ListUnsettled(ctx context.Context) ([]Sandbox, error) {
	return m.sandboxes(func(s Sandbox) bool { return !m.withOwner(s).settled() }), nil
}

func (m *Memory) PendingSuspended(ctx context.Context, ownerID string, limit int) ([]string, error) {
	l := m.sandboxes(func(s Sandbox) bool { return s.OwnerID == ownerID && s.Suspended == "" && !m.withOwner(s).settled() })
	slices.SortFunc(l, func(a, b Sandbox) int { return cmp.Compare(a.ID, b.ID) })
	out := []string{}
	for _, s := range l[:min(len(l), limit)] {
		out = append(out, s.ID)
	}
	return out, nil
}

func (m *Memory) MarkSuspended(ctx context.Context, id, nodeID, old, mark string) error {
	return m.changeSandbox(id, func(s *Sandbox) error {
		if s.Suspended != old || s.NodeID != nodeID {
			return ErrConflict
		}
		s.Suspended = mark
		return nil
	})
}

// changeSandbox writes what change makes of a live sandbox.
func (m *Memory) changeSandbox(id string, change func(*Sandbox) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data.Sandboxes[id]
	if !ok || s.DeletedAt != nil {
		return ErrNotFound
	}
	if err := change(&s); err != nil {
		return err
	}
	s.UpdatedAt = time.Now().UTC()
	m.data.Sandboxes[id] = s
	m.noteDisk(id, s.UpdatedAt)
	return m.persist()
}

func (m *Memory) SetSandboxSize(ctx context.Context, id string, vcpus, memoryMiB, diskMiB int) error {
	return m.changeSandbox(id, func(s *Sandbox) error {
		s.VCPUs, s.MemoryMiB, s.DiskMiB = vcpus, memoryMiB, diskMiB
		return nil
	})
}

func (m *Memory) SetSandboxExpiry(ctx context.Context, id string, at *time.Time) error {
	return m.changeSandbox(id, func(s *Sandbox) error {
		s.ExpiresAt = at
		return nil
	})
}

func (m *Memory) SetStoredBytes(ctx context.Context, nodeID string, bytes map[string]int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	for id, s := range m.data.Sandboxes {
		if s.NodeID == nodeID && s.DeletedAt == nil && s.StoredBytes != bytes[id] {
			s.StoredBytes = bytes[id]
			m.data.Sandboxes[id] = s
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return m.persist()
}

// ---- SQL ----

// ownersSchema is migration 23.
func ownersSchema(pg bool) string {
	at, add := "INTEGER", "ADD COLUMN"
	if pg {
		at, add = "TIMESTAMPTZ", "ADD COLUMN IF NOT EXISTS"
	}
	return `
CREATE TABLE IF NOT EXISTS owners (
    id                TEXT PRIMARY KEY,
    limits            TEXT NOT NULL DEFAULT '{}',
    default_template  TEXT NOT NULL DEFAULT '',
    default_snapshot  TEXT NOT NULL DEFAULT '',
    suspended_reason  TEXT NOT NULL DEFAULT '',
    suspended_at      ` + at + `,
    created_at        ` + at + ` NOT NULL,
    updated_at        ` + at + ` NOT NULL
);
CREATE INDEX IF NOT EXISTS owners_suspended ON owners (id) WHERE suspended_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS api_keys_owner ON api_keys (owner_id);
ALTER TABLE sandboxes ` + add + ` vcpus INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sandboxes ` + add + ` memory_mib INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sandboxes ` + add + ` disk_mib INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sandboxes ` + add + ` stored_bytes BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sandboxes ` + add + ` from_snapshot TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ` + add + ` suspended TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS sandboxes_suspended ON sandboxes (id) WHERE suspended <> '' AND deleted_at IS NULL;
ALTER TABLE nodes ` + add + ` features TEXT NOT NULL DEFAULT ''
`
}

// ownerDecided are the columns of owners about which GetOwner's caller may have
// no row: all of them can be NULL.
const ownerDecided = "o.limits, o.default_template, o.default_snapshot, o.default_vcpus, o.default_memory_mib, o.default_disk_mib, o.starts_blocked, o.cpu, o.pools, o.suspended_reason, o.suspended_at, o.created_at, o.updated_at"

// ownerRow scans ownerDecided.
type ownerRow struct {
	limits, template, snapshot, blocked, cpu, pools, reason sql.NullString
	vcpus, memory, disk                                     sql.NullInt64
	since, created, updated                                 any
}

func (r *ownerRow) dest() []any {
	return []any{&r.limits, &r.template, &r.snapshot, &r.vcpus, &r.memory, &r.disk, &r.blocked, &r.cpu, &r.pools, &r.reason, &r.since, &r.created, &r.updated}
}

// owner is nil without a row.
func (r *ownerRow) owner(id string) (*Owner, error) {
	if !r.limits.Valid {
		return nil, nil
	}
	o := &Owner{ID: id, DefaultTemplate: r.template.String, DefaultSnapshot: r.snapshot.String,
		DefaultSize: Size{VCPUs: int(r.vcpus.Int64), MemoryMiB: int(r.memory.Int64), DiskMiB: int(r.disk.Int64)},
		CreatedAt:   scanTime(r.created), UpdatedAt: scanTime(r.updated)}
	if err := json.Unmarshal([]byte(r.limits.String), &o.Limits); err != nil {
		return nil, fmt.Errorf("store: the limits of the owner %s: %w", id, err)
	}
	var err error
	if o.StartsBlocked, err = parseOr[proto.StartsBlocked](r.blocked.String); err != nil {
		return nil, fmt.Errorf("store: why the owner %s may start nothing: %w", id, err)
	}
	if o.CPU, err = parseOr[proto.CPUGuard](r.cpu.String); err != nil {
		return nil, fmt.Errorf("store: the CPU limit of the owner %s: %w", id, err)
	}
	if o.Pools, err = parseOr[proto.OwnerPools](r.pools.String); err != nil {
		return nil, fmt.Errorf("store: the pools of the owner %s: %w", id, err)
	}
	if at := scanTimePtr(r.since); at != nil {
		o.Suspension = &Suspension{Reason: r.reason.String, Since: *at}
	}
	return o, nil
}

const (
	insertOwner = "INSERT INTO owners (id, limits, default_template, default_snapshot, default_vcpus, default_memory_mib, default_disk_mib, starts_blocked, cpu, pools, suspended_reason, suspended_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
	allOwners   = "SELECT id FROM owners UNION SELECT owner_id FROM api_keys UNION SELECT owner_id FROM sandboxes WHERE deleted_at IS NULL"
	ownerQuery  = "SELECT ids.id, " + ownerDecided + `,
		(SELECT MIN(created_at) FROM api_keys k WHERE k.owner_id = ids.id),
		(SELECT MIN(created_at) FROM sandboxes s WHERE s.owner_id = ids.id AND s.deleted_at IS NULL)
		FROM (%s) ids LEFT JOIN owners o ON o.id = ids.id`
)

func (s *SQL) ownerArgs(o Owner) ([]any, error) {
	limits, err := json.Marshal(o.Limits)
	if err != nil {
		return nil, err
	}
	var reason string
	var since *time.Time
	if o.Suspension != nil {
		reason, since = o.Suspension.Reason, &o.Suspension.Since
	}
	blocked, err := textOr(o.StartsBlocked)
	if err != nil {
		return nil, err
	}
	cpu, err := textOr(o.CPU)
	if err != nil {
		return nil, err
	}
	pools, err := textOr(o.Pools)
	if err != nil {
		return nil, err
	}
	return []any{o.ID, string(limits), o.DefaultTemplate, o.DefaultSnapshot, o.DefaultSize.VCPUs, o.DefaultSize.MemoryMiB, o.DefaultSize.DiskMiB, blocked, cpu, pools, reason, s.timePtr(since), s.timeArg(o.CreatedAt), s.timeArg(o.UpdatedAt)}, nil
}

func scanOwner(sc interface{ Scan(...any) error }) (Owner, error) {
	var id string
	var row ownerRow
	var key, sandbox any
	if err := sc.Scan(append(append([]any{&id}, row.dest()...), &key, &sandbox)...); err != nil {
		return Owner{}, err
	}
	o, err := row.owner(id)
	if err != nil {
		return Owner{}, err
	}
	if o != nil {
		return *o, nil
	}
	first := scanTimePtr(key)
	if at := scanTimePtr(sandbox); first == nil || at != nil && at.Before(*first) {
		first = at
	}
	if first == nil {
		return Owner{}, sql.ErrNoRows
	}
	return Owner{ID: id, CreatedAt: *first, UpdatedAt: *first}, nil
}

func (s *SQL) GetOwner(ctx context.Context, id string) (Owner, error) {
	return s.getOwner(ctx, s.rdb, id)
}

func (s *SQL) getOwner(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, id string) (Owner, error) {
	o, err := scanOwner(q.QueryRowContext(ctx, s.rebind(fmt.Sprintf(ownerQuery, "SELECT CAST(? AS TEXT) AS id")), id))
	if errors.Is(err, sql.ErrNoRows) {
		return Owner{}, ErrNotFound
	}
	return o, err
}

// nextOwners is allOwners without those that are not on the page p. It reads the
// indexes from there on, and only as far as the page goes. (Those of Postgres
// are in the order of its locale, and the page is not.)
func nextOwners(p OwnerPage) (q string, args []any) {
	parts := []string{
		"SELECT id FROM owners WHERE id > ? ORDER BY id LIMIT ?",
		"SELECT DISTINCT owner_id FROM api_keys WHERE owner_id > ? ORDER BY owner_id LIMIT ?",
		"SELECT DISTINCT owner_id FROM sandboxes WHERE deleted_at IS NULL AND owner_id > ? ORDER BY owner_id LIMIT ?",
	}
	if p.Suspended != nil && *p.Suspended {
		parts = []string{"SELECT id FROM owners WHERE suspended_at IS NOT NULL AND id > ? ORDER BY id LIMIT ?"}
	} else if p.Suspended != nil {
		for i, id := range []string{"id", "owner_id", "owner_id"} {
			parts[i] = strings.Replace(parts[i], " WHERE ", " WHERE "+id+" NOT IN (SELECT id FROM owners WHERE suspended_at IS NOT NULL) AND ", 1)
		}
	}
	for i, part := range parts {
		parts[i] = "SELECT * FROM (" + part + ")"
		args = append(args, p.After, p.Limit)
	}
	return strings.Join(parts, " UNION "), args
}

func (s *SQL) ownersQuery(p OwnerPage) (string, []any) {
	id := "ids.id"
	if s.pg {
		id += ` COLLATE "C"` // the order of Go, and of SQLite
	}
	ids, args := allOwners, []any(nil)
	if !s.pg {
		ids, args = nextOwners(p)
	}
	q, args := fmt.Sprintf(ownerQuery, ids)+" WHERE "+id+" > ?", append(args, p.After)
	if p.Suspended != nil {
		q += " AND o.suspended_at IS "
		if *p.Suspended {
			q += "NOT "
		}
		q += "NULL"
	}
	return q + " ORDER BY " + id + " LIMIT ?", append(args, p.Limit)
}

func (s *SQL) ListOwners(ctx context.Context, p OwnerPage) ([]Owner, error) {
	q, args := s.ownersQuery(p)
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Owner{}
	for rows.Next() {
		o, err := scanOwner(rows)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ownerLock serializes what counts what an owner has with what adds to it, and
// with the changes of what they may have.
func ownerLock(id string) string { return "quota/" + id }

// changeOwner writes what change makes of the owner id.
func (s *SQL) changeOwner(ctx context.Context, id string, at time.Time, change func(*sql.Tx, *Owner) error) (Owner, error) {
	var o Owner
	err := s.ownerTx(ctx, id, func(tx *sql.Tx) (err error) {
		if err := s.txLock(ctx, tx, ownerLock(id)); err != nil {
			return err
		}
		if o, err = s.getOwner(ctx, tx, id); errors.Is(err, ErrNotFound) {
			o, err = Owner{ID: id, CreatedAt: at}, nil
		}
		if err != nil {
			return err
		}
		before := o.Guard()
		if err := change(tx, &o); err != nil {
			return err
		}
		if guardText(before) != guardText(o.Guard()) {
			if err := s.guardChanged(ctx, tx, id); err != nil {
				return err
			}
		}
		o.UpdatedAt = at
		args, err := s.ownerArgs(o)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.rebind(insertOwner+` ON CONFLICT (id) DO UPDATE SET limits = excluded.limits, default_template = excluded.default_template,
			default_snapshot = excluded.default_snapshot,
			default_vcpus = excluded.default_vcpus, default_memory_mib = excluded.default_memory_mib, default_disk_mib = excluded.default_disk_mib, starts_blocked = excluded.starts_blocked, cpu = excluded.cpu, pools = excluded.pools, suspended_reason = excluded.suspended_reason, suspended_at = excluded.suspended_at, updated_at = excluded.updated_at`), args...)
		return err
	})
	if err != nil {
		return Owner{}, err
	}
	return o, nil
}

func (s *SQL) SetOwner(ctx context.Context, id string, ch OwnerChange) (Owner, error) {
	return s.changeOwner(ctx, id, time.Now().UTC(), func(tx *sql.Tx, o *Owner) error {
		if ch.Default != nil && ch.Default.Snapshot != "" {
			var one int
			err := tx.QueryRowContext(ctx, s.rebind("SELECT 1 FROM snapshots WHERE id = ? AND owner_id = ? AND state = 'ready'"), ch.Default.Snapshot, id).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrConflict
			}
			if err != nil {
				return err
			}
		}
		o.apply(ch)
		return nil
	})
}

func (s *SQL) SuspendOwner(ctx context.Context, id, reason string, at time.Time) (Owner, error) {
	return s.changeOwner(ctx, id, at.UTC(), func(_ *sql.Tx, o *Owner) error {
		o.suspend(reason, at)
		return nil
	})
}

// errUnchanged leaves changeOwner without a write.
var errUnchanged = errors.New("store: unchanged")

func (s *SQL) ResumeOwner(ctx context.Context, id string, at time.Time) (Owner, error) {
	if _, err := s.GetOwner(ctx, id); err != nil {
		return Owner{}, err
	}
	o, err := s.changeOwner(ctx, id, at.UTC(), func(tx *sql.Tx, o *Owner) error {
		if o.Suspension == nil {
			return errUnchanged
		}
		took := max(at.Sub(o.Suspension.Since), 0)
		o.Suspension = nil
		// SQLite has the times as nanoseconds.
		later, arg := "expires_at + ?", any(took.Nanoseconds())
		if s.pg {
			later, arg = "expires_at + ? * INTERVAL '1 microsecond'", took.Microseconds()
		}
		_, err := tx.ExecContext(ctx, s.rebind("UPDATE sandboxes SET expires_at = "+later+" WHERE "+s.byID("owner_id = ? AND deleted_at IS NULL AND expires_at IS NOT NULL AND state <> 'error'")), arg, id)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.rebind("UPDATE sandbox_queue SET expires_at = "+later+" WHERE owner_id = ?"), arg, id)
		return err
	})
	if errors.Is(err, errUnchanged) {
		return s.GetOwner(ctx, id)
	}
	return o, err
}

const ownerStorage = "COALESCE((SELECT SUM(size_bytes) FROM snapshots WHERE owner_id = ?), 0), COALESCE((SELECT SUM(stored_bytes) FROM sandboxes WHERE owner_id = ? AND deleted_at IS NULL), 0)"

const useQuery = "SELECT (SELECT COUNT(*) FROM sandboxes WHERE owner_id = ? AND deleted_at IS NULL AND state <> 'lost'), (SELECT COUNT(*) FROM sandbox_queue WHERE owner_id = ? AND placed = ?), (SELECT COUNT(*) FROM snapshots WHERE owner_id = ?), " + ownerStorage

func (s *SQL) UseOfOwner(ctx context.Context, id string) (u OwnerUse, err error) {
	err = s.queryRow(ctx, useQuery, id, id, s.boolArg(false), id, id, id).
		Scan(&u.Sandboxes, &u.Queued, &u.Snapshots, &u.SnapshotBytes, &u.AsleepBytes)
	return u, err
}

// decided is the row of the owner id, or nil.
func (s *SQL) decided(ctx context.Context, tx *sql.Tx, id string) (*Owner, error) {
	var row ownerRow
	err := tx.QueryRowContext(ctx, s.rebind("SELECT "+ownerDecided+" FROM owners o WHERE o.id = ?"), id).Scan(row.dest()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return row.owner(id)
}

// checkStorageTx is checkStorage with what the owner has now. The caller holds
// the lock of the owner.
func (s *SQL) checkStorageTx(ctx context.Context, tx *sql.Tx, id string, l OwnerLimits, check func(OwnerLimits, int64) error) error {
	if _, ok := Limited(l.MaxStorageMiB); !ok {
		return nil
	}
	var snapshots, asleep int64
	if err := tx.QueryRowContext(ctx, s.rebind("SELECT "+ownerStorage), id, id).Scan(&snapshots, &asleep); err != nil {
		return err
	}
	return check(l, snapshots+asleep)
}

func (s *SQL) SuspendedOwners(ctx context.Context) ([]string, error) {
	return s.strings(ctx, "SELECT id FROM owners WHERE suspended_at IS NOT NULL ORDER BY id")
}

func (s *SQL) strings(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Each half has an index with only what it looks for: most of the time that is
// nothing.
const (
	toSuspend      = "sandboxes.deleted_at IS NULL AND sandboxes.suspended = '' AND sandboxes.state NOT IN ('lost', 'error') AND sandboxes.owner_id IN (SELECT id FROM owners WHERE suspended_at IS NOT NULL)"
	toUnsuspend    = "sandboxes.deleted_at IS NULL AND sandboxes.suspended <> '' AND sandboxes.state NOT IN ('lost', 'error') AND NOT EXISTS (SELECT 1 FROM owners o WHERE o.id = sandboxes.owner_id AND o.suspended_at IS NOT NULL)"
	unsettledQuery = "SELECT " + selectSandboxCols + " FROM sandboxes WHERE " + toSuspend + " UNION ALL SELECT " + selectSandboxCols + " FROM sandboxes WHERE " + toUnsuspend
)

func (s *SQL) ListUnsettled(ctx context.Context) ([]Sandbox, error) {
	return s.sandboxes(ctx, unsettledQuery)
}

func (s *SQL) PendingSuspended(ctx context.Context, ownerID string, limit int) ([]string, error) {
	return s.strings(ctx, "SELECT id FROM sandboxes WHERE owner_id = ? AND "+toSuspend+" ORDER BY id LIMIT ?", ownerID, limit)
}

func (s *SQL) MarkSuspended(ctx context.Context, id, nodeID, old, mark string) error {
	err := affected(s.exec(ctx, "UPDATE sandboxes SET suspended = ? WHERE id = ? AND node_id = ? AND suspended = ? AND deleted_at IS NULL", mark, id, nodeID, old))
	if errors.Is(err, ErrNotFound) {
		if _, gerr := s.GetSandbox(ctx, id); gerr != nil {
			return gerr
		}
		err = ErrConflict
	}
	return err
}

func (s *SQL) SetSandboxSize(ctx context.Context, id string, vcpus, memoryMiB, diskMiB int) error {
	return affected(s.exec(ctx, "UPDATE sandboxes SET vcpus = ?, memory_mib = ?, disk_mib = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL",
		vcpus, memoryMiB, diskMiB, s.timeArg(time.Now().UTC()), id))
}

func (s *SQL) SetSandboxExpiry(ctx context.Context, id string, at *time.Time) error {
	return affected(s.exec(ctx, "UPDATE sandboxes SET expires_at = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL",
		s.timePtr(at), s.timeArg(time.Now().UTC()), id))
}

func (s *SQL) SetStoredBytes(ctx context.Context, nodeID string, bytes map[string]int64) error {
	rows, err := s.query(ctx, "SELECT id, stored_bytes FROM sandboxes WHERE node_id = ? AND deleted_at IS NULL", nodeID)
	if err != nil {
		return err
	}
	changed := map[string]int64{}
	for rows.Next() {
		var id string
		var had int64
		if err := rows.Scan(&id, &had); err != nil {
			rows.Close()
			return err
		}
		if now := bytes[id]; now != had {
			changed[id] = now
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for ids := range slices.Chunk(slices.Sorted(maps.Keys(changed)), usageStep) {
		if err := s.storeBytes(ctx, nodeID, ids, changed); err != nil {
			return err
		}
	}
	return nil
}

// storeBytes writes what the sandboxes ids of a node take, with one statement
// for all of them.
func (s *SQL) storeBytes(ctx context.Context, nodeID string, ids []string, bytes map[string]int64) error {
	var args []any
	for _, id := range ids {
		args = append(args, id, bytes[id])
	}
	args = append(args, nodeID)
	with := "WITH v (id, bytes) AS (VALUES (CAST(? AS TEXT), CAST(? AS BIGINT))" + strings.Repeat(", (?, ?)", len(ids)-1) + ") UPDATE sandboxes SET stored_bytes = v.bytes FROM "
	if !s.pg {
		_, err := s.exec(ctx, with+"v WHERE sandboxes.id = v.id AND node_id = ?", args...)
		return err
	}
	// While it holds many rows it must not wait for one: whoever has that one may
	// wait for one of these. What somebody else holds is left out, and written
	// alone after that.
	rows, err := s.db.QueryContext(ctx, s.rebind(with+`(SELECT b.id, v.bytes FROM sandboxes b JOIN v ON b.id = v.id WHERE b.node_id = ? FOR UPDATE OF b SKIP LOCKED) v
		WHERE sandboxes.id = v.id RETURNING sandboxes.id`), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	wrote := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		wrote[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if wrote[id] {
			continue
		}
		if _, err := s.exec(ctx, "UPDATE sandboxes SET stored_bytes = ? WHERE id = ? AND node_id = ?", bytes[id], id, nodeID); err != nil {
			return err
		}
	}
	return nil
}

// defaultSizeSchema is migration 31: Owner.DefaultSize.
func defaultSizeSchema(pg bool) string {
	add := "ADD COLUMN"
	if pg {
		add += " IF NOT EXISTS"
	}
	return `
ALTER TABLE owners ` + add + ` default_vcpus INTEGER NOT NULL DEFAULT 0;
ALTER TABLE owners ` + add + ` default_memory_mib INTEGER NOT NULL DEFAULT 0;
ALTER TABLE owners ` + add + ` default_disk_mib INTEGER NOT NULL DEFAULT 0;
`
}

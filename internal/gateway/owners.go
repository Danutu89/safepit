package gateway

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// What was decided about an owner (docs/ADMIN-API.md): limits and a default,
// here, and suspension, in suspension.go. The store checks the limits where it
// writes what they count.

const (
	maxSuspendReason = 500
	// maxPending is how many sandboxes a suspension names.
	maxPending = 100
	// limitConcurrent is the limit of a key among those of its owner.
	limitConcurrent = "max_concurrent"
)

// limits are those of the owner c acts for.
func (c caller) limits() store.OwnerLimits {
	if c.own == nil {
		return store.OwnerLimits{}
	}
	return c.own.Limits
}

// ownerErr is the answer for what the store refused because of the owner.
// Another error stays as it is.
func ownerErr(err error) error {
	var le *store.LimitError
	var qe *store.QuotaError
	var se *store.SuspendedError
	var be *store.StartsBlockedError
	switch {
	case errors.As(err, &be):
		return blockedErr(be.Why)
	case errors.As(err, &se):
		return &apiError{code: http.StatusForbidden, kind: proto.CodeOwnerSuspended, msg: se.Error()}
	case errors.As(err, &qe):
		name := store.LimitSandboxes
		if qe.Key {
			name = limitConcurrent
		} else if qe.Own {
			name = store.LimitOwnSandboxes
		}
		out := quotaError(qe.Error())
		out.limit = &proto.ErrorLimit{Name: name, Max: int64(qe.Max), Used: int64(qe.Used)}
		return out
	case errors.As(err, &le):
		out := &apiError{code: http.StatusForbidden, kind: proto.CodeLimitExceeded, msg: le.Error()}
		switch le.Name {
		case store.LimitStorage, store.LimitQueued, store.LimitSnapshots, store.LimitNodes:
			out = quotaError(le.Error())
		case store.LimitRequests, store.LimitStartsMinute, store.LimitStartsHour, store.LimitStartsDay:
			out = quotaError(le.Error())
			out.retryAfter = int(math.Ceil(le.RetryAfter.Seconds())) // none when waiting doesn't help
		}
		out.limit = &proto.ErrorLimit{Name: le.Name, Max: le.Max, Asked: le.Asked, Used: le.Used}
		return out
	}
	return err
}

// checkSize refuses a size that no sandbox can have; nil is not said.
func checkSize(vcpus, memoryMiB, diskMiB *int) error {
	for _, f := range []struct {
		name     string
		given    *int
		min, max int
	}{
		{"vcpus", vcpus, 1, proto.MaxVCPUs},
		{"memory_mib", memoryMiB, proto.MinMemoryMiB, proto.MaxMemoryMiB},
		{"disk_mib", diskMiB, proto.MinDiskMiB, proto.MaxDiskMiB},
	} {
		if f.given != nil && (*f.given < f.min || *f.given > f.max) {
			return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("%s must be from %d to %d", f.name, f.min, f.max)}
		}
	}
	return nil
}

// given is v for checkSize, where 0 is not said.
func given(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}

// orLimit is the size v that a request left out, or the limit if that is less.
func orLimit(v int, limit *int) int {
	if most, ok := store.Limited(limit); ok {
		return min(v, most)
	}
	return v
}

func limitsSize(l store.OwnerLimits) bool {
	return slices.ContainsFunc([]*int{l.MaxVCPUsPerSandbox, l.MaxMemoryMiBPerSandbox, l.MaxDiskMiBPerSandbox}, func(v *int) bool {
		_, ok := store.Limited(v)
		return ok
	})
}

// sized is sb with the size it has now, or with next the one it starts with,
// when its owner has a limit on that. An older sandbox on an older node has none
// that anybody knows.
func (s *Server) sized(ctx context.Context, c caller, sb store.Sandbox, nc *nodeConn, next bool) (store.Sandbox, error) {
	if !limitsSize(c.limits()) {
		return sb, nil
	}
	var ns proto.NodeSandbox
	if err := nc.do(ctx, http.MethodGet, "/internal/v1/sandboxes/"+sb.ID, nil, &ns); err != nil {
		return sb, err
	}
	size := ns.Size
	if next && ns.NextSize != nil {
		size = ns.NextSize
	}
	if size != nil {
		sb.VCPUs, sb.MemoryMiB, sb.DiskMiB = size.VCPUs, size.MemoryMiB, size.DiskMiB
	}
	if sb.VCPUs == 0 || sb.MemoryMiB == 0 || sb.DiskMiB == 0 {
		return sb, &apiError{code: http.StatusConflict, kind: proto.CodeNodeTooOld,
			msg: "the size of this sandbox is not known, and its owner has a limit: whoever runs the server has to upgrade the node " + sb.NodeID}
	}
	return sb, nil
}

// fits is sized, and refuses a sandbox that is over a limit.
func (s *Server) fits(ctx context.Context, c caller, sb store.Sandbox, nc *nodeConn, next bool) (store.Sandbox, error) {
	sb, err := s.sized(ctx, c, sb, nc, next)
	if err == nil {
		err = ownerErr(c.limits().CheckSize(sb.VCPUs, sb.MemoryMiB, sb.DiskMiB))
	}
	return sb, err
}

// noteSize records the size that a node says a sandbox has.
func (s *Server) noteSize(ctx context.Context, sb *store.Sandbox, size *proto.Size) {
	if size == nil || sb.VCPUs == size.VCPUs && sb.MemoryMiB == size.MemoryMiB && sb.DiskMiB == size.DiskMiB {
		return
	}
	sb.VCPUs, sb.MemoryMiB, sb.DiskMiB = size.VCPUs, size.MemoryMiB, size.DiskMiB
	if err := s.cfg.Store.SetSandboxSize(context.WithoutCancel(ctx), sb.ID, size.VCPUs, size.MemoryMiB, size.DiskMiB); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.WarnContext(ctx, "the size of a sandbox is not recorded", "sandbox", sb.ID, "err", err)
	}
}

// defaults fills in what a sandbox starts from when req doesn't say, and its
// size. The snapshot is returned: a key may use it without seeing it.
func (s *Server) defaults(ctx context.Context, c caller, req *proto.CreateSandboxRequest) (*store.Snapshot, error) {
	if req.Template != "" || req.Snapshot != "" || c.own == nil {
		return nil, nil
	}
	gone := func(what, id string) error {
		return &apiError{code: http.StatusConflict, kind: proto.CodeDefaultMissing,
			msg: "the default " + what + " of this owner, " + id + ", can't be used any more: name a template or a snapshot"}
	}
	size, l := c.own.DefaultSize, c.limits()
	req.VCPUs = cmp.Or(req.VCPUs, orLimit(size.VCPUs, l.MaxVCPUsPerSandbox))
	req.MemoryMiB = cmp.Or(req.MemoryMiB, orLimit(size.MemoryMiB, l.MaxMemoryMiBPerSandbox))
	if id := c.own.DefaultTemplate; id != "" {
		req.DiskMiB = cmp.Or(req.DiskMiB, orLimit(size.DiskMiB, l.MaxDiskMiBPerSandbox))
		if _, err := s.cfg.Store.GetTemplate(ctx, id); errors.Is(err, store.ErrNotFound) {
			return nil, gone("template", id)
		} else if err != nil {
			return nil, err
		}
		req.Template = id
	}
	id := c.own.DefaultSnapshot
	if id == "" {
		return nil, nil
	}
	sn, err := s.cfg.Store.GetSnapshot(ctx, c.owner, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && (sn.ID != id || sn.State != proto.SnapshotReady) {
		return nil, gone("snapshot", id)
	}
	if err != nil {
		return nil, err
	}
	if size.DiskMiB != 0 && req.DiskMiB == 0 {
		cfg, err := snapshotSettings(sn)
		if err != nil {
			return nil, err
		}
		req.DiskMiB = max(orLimit(size.DiskMiB, l.MaxDiskMiBPerSandbox), cfg.leastDisk(sn))
	}
	return &sn, nil
}

// ---- answers ----

func protoDefault(o store.Owner) *proto.OwnerDefault {
	if o.DefaultTemplate == "" && o.DefaultSnapshot == "" {
		return nil
	}
	return &proto.OwnerDefault{Template: o.DefaultTemplate, Snapshot: o.DefaultSnapshot,
		VCPUs: o.DefaultSize.VCPUs, MemoryMiB: o.DefaultSize.MemoryMiB, DiskMiB: o.DefaultSize.DiskMiB}
}

// inUse is what the owner has of what l, their limits, count.
func (s *Server) inUse(ctx context.Context, owner string, l store.OwnerLimits) (*proto.OwnerInUse, error) {
	u, err := s.cfg.Store.UseOfOwner(ctx, owner)
	out := &proto.OwnerInUse{Sandboxes: u.Sandboxes, Queued: u.Queued, Snapshots: u.Snapshots, SnapshotBytes: u.SnapshotBytes, AsleepBytes: u.AsleepBytes}
	if err == nil && l.MaxOwnSandboxes != nil {
		var own int
		own, err = s.cfg.Store.OwnSandboxes(ctx, owner)
		out.OwnSandboxes, out.Sandboxes = &own, max(u.Sandboxes-own, 0) // read one after the other
	}
	if err == nil && l.MaxStarts != nil {
		var starts proto.StartsInUse
		starts, err = s.cfg.Store.StartsOfOwner(ctx, owner, time.Now())
		out.Starts = &starts
	}
	return out, err
}

func (s *Server) protoOwner(ctx context.Context, o store.Owner) (proto.Owner, error) {
	out := proto.Owner{ID: o.ID, Limits: proto.OwnerLimits(o.Limits), Default: protoDefault(o), Pools: o.Pools, StartsBlocked: o.StartsBlocked, CPULimited: o.CPULimited(time.Now()), CreatedAt: o.CreatedAt.UTC(), UpdatedAt: o.UpdatedAt.UTC()}
	if o.Suspension == nil {
		return out, nil
	}
	pending, err := s.cfg.Store.PendingSuspended(ctx, o.ID, maxPending)
	if err != nil {
		return out, err
	}
	out.Suspension = &proto.Suspension{Reason: o.Suspension.Reason, Since: o.Suspension.Since.UTC(), State: proto.SuspensionApplied, Pending: pending}
	if len(pending) > 0 {
		out.Suspension.State = proto.SuspensionApplying
	}
	return out, nil
}

// meOwner is what the clients of an owner see of it.
func (s *Server) meOwner(ctx context.Context, c caller) (*proto.MeOwner, error) {
	out := &proto.MeOwner{Limits: proto.OwnerLimits(c.limits())}
	if c.own != nil {
		out.Default, out.StartsBlocked, out.CPULimited = protoDefault(*c.own), c.own.StartsBlocked, c.own.CPULimited(time.Now())
		if sus := c.own.Suspension; sus != nil {
			out.Suspended = &proto.MeSuspended{Reason: sus.Reason, Since: sus.Since.UTC()}
		}
	}
	if c.policy != nil {
		return out, nil
	}
	var err error
	out.InUse, err = s.inUse(ctx, c.owner, c.limits())
	return out, err
}

// ---- admin API ----

func (s *Server) ownerRoutes() {
	m := s.admin
	m.HandleFunc("GET /admin/v1/owners", s.handleAdminOwners)
	m.HandleFunc("GET /admin/v1/owners/{owner}", s.ofOwner(s.handleAdminOwner))
	m.HandleFunc("PATCH /admin/v1/owners/{owner}", s.ofOwner(s.handleAdminUpdateOwner))
	m.HandleFunc("PUT /admin/v1/owners/{owner}/suspension", s.ofOwner(s.handleAdminSuspend))
	m.HandleFunc("DELETE /admin/v1/owners/{owner}/suspension", s.ofOwner(s.handleAdminUnsuspend))
	m.HandleFunc("DELETE /admin/v1/owners/{owner}/cpu-limit", s.ofOwner(s.handleAdminLiftCPU))
}

func (s *Server) handleAdminOwners(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p := store.OwnerPage{Limit: defaultPage}
	fail := func(err error) { s.writeErr(w, r, err) }
	if v := q.Get("limit"); v != "" {
		var err error
		if p.Limit, err = strconv.Atoi(v); err != nil || p.Limit < 1 || p.Limit > maxPage {
			fail(badBody("limit must be from 1 to %d", maxPage))
			return
		}
	}
	if v := q.Get("cursor"); v != "" {
		after, err := base64.RawURLEncoding.DecodeString(v)
		if err != nil || !okOwner(string(after)) {
			fail(badBody("cursor must be the %s of an earlier answer", proto.HeaderNextCursor))
			return
		}
		p.After = string(after)
	}
	if q.Has("suspended") {
		is, err := queryBool(r, "suspended")
		if err != nil {
			fail(err)
			return
		}
		p.Suspended = &is
	}
	most := p.Limit
	p.Limit++ // one more tells whether there is a next page
	list, err := s.cfg.Store.ListOwners(r.Context(), p)
	if err != nil {
		fail(s.storeErr(err))
		return
	}
	if len(list) > most {
		list = list[:most]
		w.Header().Set(proto.HeaderNextCursor, base64.RawURLEncoding.EncodeToString([]byte(list[most-1].ID)))
	}
	out := make([]proto.Owner, len(list))
	for i, o := range list {
		if out[i], err = s.protoOwner(r.Context(), o); err != nil {
			fail(s.storeErr(err))
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// answerOwner writes o, as the store has it now, with what it uses.
func (s *Server) answerOwner(w http.ResponseWriter, r *http.Request, o store.Owner) {
	out, err := s.protoOwner(r.Context(), o)
	if err == nil {
		out.InUse, err = s.inUse(r.Context(), o.ID, o.Limits)
	}
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// noOwner turns the error of a store lookup into an answer.
func (s *Server) noOwner(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return &apiError{code: http.StatusNotFound, msg: "there is no such owner: nothing was made or decided for it"}
	}
	return s.storeErr(err)
}

func (s *Server) handleAdminOwner(w http.ResponseWriter, r *http.Request, owner string) {
	o, err := s.cfg.Store.GetOwner(r.Context(), owner)
	if err != nil {
		s.writeErr(w, r, s.noOwner(err))
		return
	}
	s.answerOwner(w, r, o)
}

// CheckOwnerLimits refuses limits that nothing could be under.
func CheckOwnerLimits(l proto.OwnerLimits) error {
	starts := l.MaxStarts
	if starts == nil {
		starts = &proto.StartLimits{}
	}
	for _, f := range []struct {
		name  string
		value *int
		least int
	}{
		{store.LimitSnapshots, l.MaxSnapshots, 0},
		{store.LimitRequests, l.MaxRequests, 1},
		{store.LimitNodes, l.MaxNodes, 0},
		{"max_starts.minute", starts.Minute, 0},
		{"max_starts.hour", starts.Hour, 0},
		{"max_starts.day", starts.Day, 0},
		{store.LimitSandboxes, l.MaxSandboxes, 0},
		{store.LimitOwnSandboxes, l.MaxOwnSandboxes, 0},
		{store.LimitVCPUs, l.MaxVCPUsPerSandbox, 1},
		{store.LimitMemory, l.MaxMemoryMiBPerSandbox, proto.MinMemoryMiB},
		{store.LimitDisk, l.MaxDiskMiBPerSandbox, minDiskMiB},
		{store.LimitStorage, l.MaxStorageMiB, 0},
	} {
		if f.value != nil && *f.value != store.NoLimit && (*f.value < f.least || *f.value > math.MaxInt32) {
			return badBody("limits.%s must be at least %d, or -1 for no limit", f.name, f.least)
		}
	}
	if p := l.IdlePause; p != nil {
		switch {
		case p.MinSec < 0 || p.MinSec > maxTimeoutSec || p.MaxSec < 0 || p.MaxSec > maxTimeoutSec:
			return badBody("limits.idle_pause: min_sec and max_sec must be from 1 to %d", maxTimeoutSec)
		case p.MaxSec == 0 && !p.CanDisable:
			return badBody("limits.idle_pause.max_sec is needed without can_disable")
		case p.MaxSec > 0 && p.MinSec > p.MaxSec:
			return badBody("limits.idle_pause: min_sec can't be over max_sec")
		}
	}
	if m := l.MaxRun; m != nil && (m.StartSec < 1 || m.MostSec < m.StartSec || m.MostSec > maxTimeoutSec) {
		return badBody("limits.max_run: start_sec must be at least 1, and most_sec from that to %d", maxTimeoutSec)
	}
	if l.CPU != "" && l.CPU != proto.CPUShared {
		return badBody("limits.cpu must be %q, or left out", proto.CPUShared)
	}
	for name, r := range map[string]*proto.EgressRate{"egress_rate": l.EgressRate, "own_nodes_rate": l.OwnNodesRate} {
		if r != nil && (r.BytesPerSec < proto.MinEgressRate || r.BytesPerSec > proto.MaxEgressBytes || r.BurstBytes < 0 || r.BurstBytes > proto.MaxEgressBytes) {
			return badBody("limits.%s: bytes_per_sec must be at least %d, and burst_bytes at least 0", name, proto.MinEgressRate)
		}
	}
	return nil
}

// ownerDefault checks d and gives its snapshot by id.
func ownerDefault(ctx context.Context, st store.Store, owner string, d proto.OwnerDefault) (*store.OwnerDefault, error) {
	if d.Template != "" && d.Snapshot != "" {
		return nil, badBody("default: template or snapshot, not both")
	}
	if !storableText(d.Template, d.Snapshot) {
		return nil, badBody("default: not a name")
	}
	size := store.Size{VCPUs: d.VCPUs, MemoryMiB: d.MemoryMiB, DiskMiB: d.DiskMiB}
	if err := checkSize(given(d.VCPUs), given(d.MemoryMiB), given(d.DiskMiB)); err != nil {
		return nil, badBody("default: %s", err)
	}
	if d.Template != "" {
		_, err := st.GetTemplate(ctx, d.Template)
		if errors.Is(err, store.ErrNotFound) {
			err = badBody("default: unknown template %q", d.Template)
		}
		return &store.OwnerDefault{Template: d.Template, Size: size}, err
	}
	if d.Snapshot == "" {
		if size != (store.Size{}) {
			return nil, badBody("default: a size needs a template or a snapshot")
		}
		return &store.OwnerDefault{}, nil
	}
	sn, err := st.GetSnapshot(ctx, owner, d.Snapshot)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, &apiError{code: http.StatusNotFound, msg: "this owner has no snapshot " + strconv.Quote(d.Snapshot)}
	case err != nil:
		return nil, err
	case sn.State != proto.SnapshotReady:
		return nil, notReady(sn.Name)
	case !sn.RootOnly && size != (store.Size{}):
		return nil, badBody("default: the snapshot %s has the memory of a running sandbox, and so its size: leave vcpus, memory_mib and disk_mib out, or save one with root_only", sn.Name)
	}
	if cfg, err := snapshotSettings(sn); err != nil {
		return nil, err
	} else if least := cfg.leastDisk(sn); size.DiskMiB != 0 && size.DiskMiB < least {
		return nil, badBody("default: disk_mib: the snapshot %s needs %d", sn.Name, least)
	}
	return &store.OwnerDefault{Snapshot: sn.ID, Size: size}, nil
}

func notReady(snapshot string) error {
	return &apiError{code: http.StatusConflict, msg: "the snapshot " + snapshot + " is not ready"}
}

// ChangeOwner sets the limits, the default and the pools of an owner, for the admin API and
// for sp owner set.
func ChangeOwner(ctx context.Context, st store.Store, owner string, req proto.UpdateOwnerRequest) (store.Owner, error) {
	if req.Limits == nil && req.Default == nil && req.StartsBlocked == nil && req.Pools == nil {
		return store.Owner{}, badBody("nothing to change: send limits, default, pools or starts_blocked")
	}
	if err := CheckNewOwner(ctx, st, owner); err != nil {
		return store.Owner{}, err
	}
	var ch store.OwnerChange
	if req.Limits != nil {
		if err := CheckOwnerLimits(*req.Limits); err != nil {
			return store.Owner{}, err
		}
		l := store.OwnerLimits(*req.Limits)
		ch.Limits = &l
	}
	if req.Default != nil {
		var err error
		if ch.Default, err = ownerDefault(ctx, st, owner, *req.Default); err != nil {
			return store.Owner{}, err
		}
	}
	if req.StartsBlocked != nil {
		if err := CheckStartsBlocked(*req.StartsBlocked); err != nil {
			return store.Owner{}, err
		}
		ch.StartsBlocked = req.StartsBlocked
	}
	if req.Pools != nil {
		if err := req.Pools.Check(); err != nil {
			return store.Owner{}, badBody("pools.%s", err)
		}
		ch.Pools = req.Pools
	}
	o, err := st.SetOwner(ctx, owner, ch)
	if errors.Is(err, store.ErrConflict) { // it went away meanwhile
		return o, notReady(ch.Default.Snapshot)
	}
	return o, err
}

func (s *Server) handleAdminUpdateOwner(w http.ResponseWriter, r *http.Request, owner string) {
	var req proto.UpdateOwnerRequest
	err := decodeBody(r, &req)
	var o store.Owner
	if err == nil {
		o, err = ChangeOwner(r.Context(), s.cfg.Store, owner, req)
		err = s.ownErr(err)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.kickOwners() // for the nodes
	s.answerOwner(w, r, o)
}

// CheckSuspendReason refuses a reason that clients couldn't be shown.
func CheckSuspendReason(reason string) error {
	if !shownLine(reason, maxSuspendReason) {
		return badBody("reason must be 1 to %d bytes of text on one line: the owner's clients see it", maxSuspendReason)
	}
	return nil
}

func (s *Server) handleAdminSuspend(w http.ResponseWriter, r *http.Request, owner string) {
	var req proto.SuspendRequest
	err := decodeBody(r, &req)
	if err == nil {
		err = cmp.Or(CheckSuspendReason(req.Reason), s.newOwner(r.Context(), owner))
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	o, err := s.cfg.Store.SuspendOwner(r.Context(), owner, req.Reason, time.Now())
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	s.kickOwners()
	s.answerOwner(w, r, o)
}

func (s *Server) handleAdminUnsuspend(w http.ResponseWriter, r *http.Request, owner string) {
	o, err := s.cfg.Store.ResumeOwner(r.Context(), owner, time.Now())
	if err != nil {
		s.writeErr(w, r, s.noOwner(err))
		return
	}
	s.kickOwners()
	s.answerOwner(w, r, o)
}

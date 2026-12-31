package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The three stores must give the same answers. Each operation below is decoded
// from a few bytes, applied to every store, and its answer compared as text.
// The gateway uses all these interfaces, so a difference is a gateway that
// behaves one way in tests (memory) and another one in production.

type fullStore interface {
	store.Store
	store.ReplicaStore
	store.LeaseStore
	store.SandboxQuotaStore
	store.RateLimitStore
	store.NodeRouteStore
	store.SettingsStore
	store.JoinTokenStore
	store.NodeTokenStore
	store.NodeHeartbeatStore
	CreateTemplateIfAbsent(ctx context.Context, t store.Template) error
}

// diffBase is far from the wall clock, so an answer that holds "now" can be
// told from one that holds a time the test gave.
var diffBase = time.Date(2031, 5, 6, 7, 8, 0, 0, time.UTC)

// opBytes hands out the choices of an operation sequence.
type opBytes struct{ b []byte }

func (o *opBytes) n(max int) int {
	if len(o.b) == 0 {
		return 0
	}
	v := int(o.b[0])
	o.b = o.b[1:]
	return v % max
}

// differ applies operations under a prefix of its own, so several of them can
// share a store and still have one right answer each.
type differ struct {
	st     fullStore
	prefix string
}

func (d *differ) id(kind string, i int) string { return d.prefix + kind + strconv.Itoa(i) }

func (d *differ) err(err error) string {
	var q *store.QuotaError
	var l *store.LimitError
	var b *store.StartsBlockedError
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, store.ErrNotFound):
		return "not found"
	case errors.Is(err, store.ErrConflict):
		return "conflict"
	case errors.As(err, &l):
		return fmt.Sprintf("limit %+v", *l)
	case errors.As(err, &b):
		return "blocked " + show(b.Why)
	case errors.Is(err, store.ErrJoinTokenInvalid):
		return "join invalid"
	case errors.As(err, &q):
		return "quota " + strconv.Itoa(q.Max) + " " + strconv.FormatBool(q.Key)
	}
	return "FAILED " + err.Error()
}

// show renders an answer without what may differ: the clock, and the
// nanoseconds Postgres does not keep.
func show(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "FAILED " + err.Error()
	}
	return string(b)
}

func normTime(t time.Time) time.Time {
	if d := time.Since(t); d < time.Hour && d > -time.Hour {
		return time.Unix(0, 0).UTC() // "now"
	}
	return t.UTC().Truncate(time.Microsecond)
}

func normPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := normTime(*t)
	return &v
}

func normKey(k store.APIKey) store.APIKey {
	k.CreatedAt, k.RevokedAt = normTime(k.CreatedAt), normPtr(k.RevokedAt)
	return k
}

func normNode(n store.Node) store.Node {
	n.LastHeartbeat, n.CreatedAt = normTime(n.LastHeartbeat), normTime(n.CreatedAt)
	n.TokenIssuedAt, n.PendingTokenIssuedAt = normTime(n.TokenIssuedAt), normTime(n.PendingTokenIssuedAt)
	return n
}

func normSandbox(s store.Sandbox) store.Sandbox {
	s.CreatedAt, s.UpdatedAt = normTime(s.CreatedAt), normTime(s.UpdatedAt)
	s.ExpiresAt, s.DeletedAt = normPtr(s.ExpiresAt), normPtr(s.DeletedAt)
	return s
}

func normJoin(t store.JoinToken) store.JoinToken {
	t.CreatedAt, t.ExpiresAt, t.RevokedAt = normTime(t.CreatedAt), normPtr(t.ExpiresAt), normPtr(t.RevokedAt)
	return t
}

func normSecret(s store.Secret) store.Secret {
	s.CreatedAt, s.UpdatedAt = normTime(s.CreatedAt), normTime(s.UpdatedAt)
	return s
}

func normSnapshot(s store.Snapshot) store.Snapshot {
	s.CreatedAt, s.UpdatedAt = normTime(s.CreatedAt), normTime(s.UpdatedAt)
	return s
}

func normReplica(r store.Replica) store.Replica {
	r.StartedAt, r.HeartbeatAt = normTime(r.StartedAt), normTime(r.HeartbeatAt)
	return r
}

// mine keeps the rows of this differ and renders them in the store's order.
func mine[T any](d *differ, rows []T, id func(T) string, norm func(T) T) string {
	out := []T{}
	for _, r := range rows {
		if strings.HasPrefix(id(r), d.prefix) {
			out = append(out, norm(r))
		}
	}
	return show(out)
}

const diffOps = 44

const diffPolicy = `{"allow_domains":["a.example"]}`

// seed writes the rows the foreign keys of the SQL stores ask for.
func (d *differ) seed(ctx context.Context) error {
	for i := range 2 {
		if err := d.st.UpsertTemplate(ctx, store.Template{ID: d.id("t", i), Name: d.id("tn", i), VCPUs: 1, MemoryMiB: 128, CreatedAt: diffBase}); err != nil {
			return err
		}
		if err := d.st.UpsertNode(ctx, store.Node{ID: d.id("n", i), URL: "http://n", Runtime: "local", State: "ready", LastHeartbeat: diffBase, CreatedAt: diffBase}); err != nil {
			return err
		}
	}
	return nil
}

func (d *differ) time(o *opBytes) time.Time {
	return diffBase.Add(time.Duration(o.n(8)) * 10 * time.Second)
}

func (d *differ) timePtr(o *opBytes) *time.Time {
	if o.n(2) == 0 {
		return nil
	}
	t := d.time(o)
	return &t
}

func (d *differ) node(o *opBytes) store.Node {
	n := store.Node{
		ID: d.id("n", o.n(3)), URL: "http://n" + strconv.Itoa(o.n(3)), Runtime: "local", Capacity: o.n(4),
		TokenHash: d.id("h", o.n(3)), TokenEnc: []string{"", "enc"}[o.n(2)],
		State: []string{"ready", "draining", "offline"}[o.n(3)], Sandboxes: o.n(5), Version: "v",
		SnapshotsShared: o.n(2) == 1, LastHeartbeat: d.time(o), TokenRotate: o.n(4) == 1,
	}
	if o.n(2) == 1 {
		n.PendingTokenHash, n.PendingTokenEnc, n.PendingTokenIssuedAt = d.id("p", o.n(3)), "penc", d.time(o)
	}
	if o.n(2) == 1 {
		n.TokenIssuedAt = d.time(o)
	}
	if o.n(2) == 1 {
		n.CreatedAt = d.time(o)
	}
	return n
}

func (d *differ) sandbox(o *opBytes) store.Sandbox {
	s := store.Sandbox{
		ID: d.id("s", o.n(6)), OwnerID: d.id("o", o.n(2)), TemplateID: d.id("t", o.n(2)), Runtime: "local",
		State: []string{"creating", "running", "paused", "hibernated", "lost", "failed"}[o.n(6)],
		// Distinct times: rows created in the same instant are ordered by id.
		CreatedAt: d.time(o), ExpiresAt: d.timePtr(o),
	}
	if o.n(2) == 1 {
		s.NodeID = d.id("n", o.n(2))
	}
	switch o.n(4) {
	case 1:
		s.Metadata = map[string]string{}
	case 2:
		s.Metadata = map[string]string{"k": "v", "é\"\\": "</script>\u2028 \t"}
	}
	s.PreviewAuth = []string{"", "token", "public"}[o.n(3)]
	s.SnapshotKey = []string{"", "snap/1"}[o.n(2)]
	s.APIKeyID = []string{"", d.id("k", 0), d.id("k", 1)}[o.n(3)]
	s.EgressPolicy = []string{"", diffPolicy}[o.n(2)]
	s.IdlePauseSec, s.IdleDeleteSec = o.n(3), o.n(3)
	return s
}

// guard is a step with what guards.go of the stores has.
func (d *differ) guard(ctx context.Context, o *opBytes) string {
	st, owner := d.st, d.id("o", o.n(2))
	why := []proto.StartsBlocked{{}, {Code: "a", Message: "m"}, {Code: "b", Message: "é", URL: "https://x"}}
	most := func() *int {
		if n := o.n(5) - 1; n >= -1 && n < 3 {
			return &n
		}
		return nil
	}
	switch o.n(8) {
	case 6:
		at := d.time(o)
		err := st.LimitCPU(ctx, owner, at, d.time(o))
		own, err2 := st.GetOwner(ctx, owner)
		return "LimitCPU: " + d.err(err) + d.err(err2) + show(own.CPU)
	case 7:
		own, err := st.LiftCPU(ctx, owner, d.time(o))
		return "LiftCPU: " + d.err(err) + show(own.CPU)
	case 0:
		return "ForgetStarts: " + d.err(st.ForgetStarts(ctx, d.id("s", o.n(6))))
	case 1:
		g := proto.NodeGuard{}
		if b := why[o.n(3)]; b.Code != "" {
			g.NoStart = &b
		}
		if n := o.n(4); n < 3 {
			g.IdlePauseSec = &n
		}
		return "MarkGuarded: " + d.err(st.MarkGuarded(ctx, d.id("s", o.n(6)), d.id("n", o.n(2)), g))
	case 2:
		u, err := st.StartsOfOwner(ctx, owner, d.time(o))
		return "StartsOfOwner: " + d.err(err) + show(u)
	case 3:
		r, at := d.id("r", o.n(3)), d.time(o)
		if err := st.HeartbeatReplica(ctx, r, at); err != nil { // as for ReplaceNodeRoutes
			return "SetRequests: " + d.err(err)
		}
		ok, err := st.SetRequests(ctx, owner, r, o.n(4), o.n(6)-1, d.time(o))
		return "SetRequests: " + strconv.FormatBool(ok) + " " + d.err(err)
	}
	ch := store.OwnerChange{Limits: &store.OwnerLimits{MaxSnapshots: most()}}
	if o.n(2) == 1 {
		ch.Limits.MaxStarts = &proto.StartLimits{Minute: most(), Hour: most(), Day: most()}
	}
	if o.n(2) == 1 {
		ch.StartsBlocked = &why[o.n(3)]
	}
	if o.n(2) == 1 {
		ch.Limits.CPU = proto.CPUShared
	}
	own, err := st.SetOwner(ctx, owner, ch)
	return "SetOwner: " + d.err(err) + show(own.Limits) + show(own.Guard())
}

// step runs one operation and renders its answer.
func (d *differ) step(ctx context.Context, o *opBytes) string {
	st := d.st
	op := o.n(diffOps)
	name := func(s string) string { return s + ": " }
	flag := func(ok bool, err error) string { return strconv.FormatBool(ok) + " " + d.err(err) }
	switch op {
	case 0:
		k := store.APIKey{ID: d.id("k", o.n(4)), OwnerID: d.id("o", o.n(2)), Name: "n", Hash: d.id("kh", o.n(4)), Prefix: "p", CreatedAt: d.time(o),
			Policy: []string{"", diffPolicy}[o.n(2)], SandboxID: []string{"", d.id("s", 0)}[o.n(2)], ParentID: []string{"", d.id("k", 0)}[o.n(2)]}
		return name("CreateAPIKey") + d.err(st.CreateAPIKey(ctx, k))
	case 1:
		k, err := st.LookupAPIKey(ctx, d.id("kh", o.n(4)))
		return name("LookupAPIKey") + d.err(err) + show(normKey(k))
	case 2:
		k, err := st.GetAPIKey(ctx, d.id("k", o.n(4)))
		return name("GetAPIKey") + d.err(err) + show(normKey(k))
	case 3:
		return name("RevokeAPIKey") + d.err(st.RevokeAPIKey(ctx, d.id("k", o.n(4)), d.time(o)))
	case 4:
		return name("UpsertNode") + d.err(st.UpsertNode(ctx, d.node(o)))
	case 5:
		n := d.node(o)
		read := store.Node{TokenHash: d.id("h", o.n(3))}
		if row, err := st.GetNode(ctx, n.ID); err == nil && o.n(4) > 0 {
			read = row
		}
		return name("UpsertNodeIfNotRevoked") + flag(st.UpsertNodeIfNotRevoked(ctx, n, read))
	case 6:
		return name("RevokeNodeToken") + d.err(st.RevokeNodeToken(ctx, d.id("n", o.n(3)), d.time(o)))
	case 7:
		return name("RequestNodeTokenRotation") + d.err(st.RequestNodeTokenRotation(ctx, d.id("n", o.n(3))))
	case 8:
		return name("ClearNodeTokenRotation") + d.err(st.ClearNodeTokenRotation(ctx, d.id("n", o.n(3))))
	case 9:
		n, err := st.GetNode(ctx, d.id("n", o.n(3)))
		return name("GetNode") + d.err(err) + show(normNode(n))
	case 10, 11:
		t := store.Template{ID: d.id("t", o.n(4)), Name: d.id("tn", o.n(4)), RootfsKey: "r", SnapshotKey: []string{"", "s"}[o.n(2)], VCPUs: o.n(3), MemoryMiB: 128, CreatedAt: d.time(o)}
		if op == 10 {
			return name("UpsertTemplate") + d.err(st.UpsertTemplate(ctx, t))
		}
		return name("CreateTemplateIfAbsent") + d.err(st.CreateTemplateIfAbsent(ctx, t))
	case 12:
		t, err := st.GetTemplate(ctx, d.id("t", o.n(4)))
		t.CreatedAt = normTime(t.CreatedAt)
		return name("GetTemplate") + d.err(err) + show(t)
	case 13, 14:
		return name("CreateSandbox") + d.err(st.CreateSandbox(ctx, d.sandbox(o)))
	case 15, 16:
		s := d.sandbox(o)
		return name("CreateSandboxWithQuota") + d.err(st.CreateSandboxWithQuota(ctx, s, store.Quota{Owner: o.n(4), Key: o.n(4), Now: d.time(o)}))
	case 17, 18:
		s, err := st.GetSandbox(ctx, d.id("s", o.n(6)))
		return name("GetSandbox") + d.err(err) + show(normSandbox(s))
	case 19:
		s := d.sandbox(o)
		if o.n(8) == 1 {
			s.DeletedAt = d.timePtr(o)
		}
		return name("UpdateSandbox") + d.err(st.UpdateSandbox(ctx, s))
	case 20:
		return name("DeleteSandbox") + d.err(st.DeleteSandbox(ctx, d.id("s", o.n(6))))
	case 21:
		return name("MarkSandboxLost") + flag(st.MarkSandboxLost(ctx, d.id("s", o.n(6)), []string{"", "why"}[o.n(2)]))
	case 22:
		l, err := st.ListSandboxes(ctx, d.id("o", o.n(2)))
		return name("ListSandboxes") + d.err(err) + mine(d, l, func(s store.Sandbox) string { return s.ID }, normSandbox)
	case 23:
		e := store.UsageEvent{SandboxID: d.id("s", o.n(6)), OwnerID: d.id("o", o.n(2)), Kind: "exec", Quantity: int64(o.n(3)), At: d.time(o)}
		return name("AppendUsage") + d.err(st.AppendUsage(ctx, e))
	case 24:
		l, err := st.ListUsage(ctx, d.id("s", o.n(6)))
		return name("ListUsage") + d.err(err) + d.usage(l)
	case 25:
		t := store.JoinToken{ID: d.id("j", o.n(4)), TokenHash: d.id("jh", o.n(4)), CreatedAt: d.time(o), ExpiresAt: d.timePtr(o), MaxUses: o.n(3)}
		return name("CreateJoinToken") + d.err(st.CreateJoinToken(ctx, t))
	case 26:
		t, err := st.ConsumeJoinToken(ctx, d.id("jh", o.n(4)), d.time(o))
		return name("ConsumeJoinToken") + d.err(err) + show(normJoin(t))
	case 27:
		if o.n(2) == 1 {
			t, err := st.GetJoinTokenByHash(ctx, d.id("jh", o.n(4)))
			return name("GetJoinTokenByHash") + d.err(err) + show(normJoin(t))
		}
		return name("RevokeJoinToken") + d.err(st.RevokeJoinToken(ctx, d.id("j", o.n(4)), d.time(o)))
	case 28:
		// staleBefore is before every time used here: another differ's
		// replicas must survive.
		r := store.Replica{ID: d.id("r", o.n(3)), InternalAddr: "a", StartedAt: d.time(o), HeartbeatAt: d.time(o), Version: "v", Host: "h", Instance: "i"}
		return name("RegisterReplica") + d.err(st.RegisterReplica(ctx, r, diffBase))
	case 29:
		if o.n(3) == 0 {
			return name("DeleteReplica") + d.err(st.DeleteReplica(ctx, d.id("r", o.n(3))))
		}
		if o.n(4) == 0 {
			return name("DrainReplica") + d.err(st.DrainReplica(ctx, d.id("r", o.n(3))))
		}
		return name("HeartbeatReplica") + d.err(st.HeartbeatReplica(ctx, d.id("r", o.n(3)), d.time(o)))
	case 30:
		switch o.n(4) {
		case 0:
			return name("DeleteNodeRoutes") + d.err(st.DeleteNodeRoutes(ctx, d.id("r", o.n(3))))
		case 1:
			routes := map[string]int{d.id("n", 0): o.n(3), d.id("n", 1): o.n(3)}
			r, at := d.id("r", o.n(3)), d.time(o)
			// Any RegisterReplica in SQL drops the routes of replicas that
			// are not registered, so only registered ones have any here.
			if err := st.HeartbeatReplica(ctx, r, at); err != nil {
				return name("ReplaceNodeRoutes") + d.err(err)
			}
			return name("ReplaceNodeRoutes") + d.err(st.ReplaceNodeRoutes(ctx, r, routes, at))
		}
		l, err := st.ListNodeRoutes(ctx, d.id("n", o.n(2)), d.id("r", o.n(4)), d.time(o), d.time(o))
		return name("ListNodeRoutes") + d.err(err) + mine(d, l, func(r store.Replica) string { return r.ID }, normReplica)
	case 31:
		lease, holder, ttl, now := d.id("l", o.n(2)), d.id("h", o.n(2)), time.Duration(o.n(3))*15*time.Second, d.time(o)
		switch o.n(4) {
		case 0:
			return name("ReleaseLease") + d.err(st.ReleaseLease(ctx, lease, holder))
		case 1:
			return name("RenewLease") + flag(st.RenewLease(ctx, lease, holder, ttl, now))
		}
		return name("AcquireLease") + flag(st.AcquireLease(ctx, lease, holder, ttl, now))
	case 32:
		// SQL drops windows over a minute older than the caller's clock, for
		// every key, so clocks further apart than that are not comparable.
		now := diffBase.Add(time.Duration(o.n(61)) * time.Second)
		ok, retry, err := st.AllowRate(ctx, d.id("k", o.n(2)), now, 60, 1+o.n(3))
		return name("AllowRate") + flag(ok, err) + " " + strconv.Itoa(retry)
	case 34:
		return name("SetAPIKeyPolicy") + d.err(st.SetAPIKeyPolicy(ctx, d.id("k", o.n(4)), strconv.Itoa(o.n(3))))
	case 35:
		if o.n(3) == 0 {
			c := store.RunChange{From: []string{"", "r1", "r2"}[o.n(3)], To: []string{"r1", "r2"}[o.n(2)], End: d.timePtr(o)}
			return name("SetSandboxRun") + d.err(st.SetSandboxRun(ctx, d.id("s", o.n(6)), c))
		}
		return name("SetSandboxEgress") + d.err(st.SetSandboxEgress(ctx, d.id("s", o.n(6)), strconv.Itoa(o.n(3)), d.uses(ctx, st, o)...))
	case 36:
		sec := store.Secret{OwnerID: d.id("o", o.n(2)), Name: []string{"a", "B", "c_1"}[o.n(3)], Domain: "x.org", Header: "H" + strconv.Itoa(o.n(2)), Config: []string{"", "{}"}[o.n(2)], Value: "v" + strconv.Itoa(o.n(3)), UpdatedAt: d.time(o)}
		if o.n(3) == 0 {
			sec.Name = []string{"x", "y"}[o.n(2)] + "/" + sec.Name
			a, err := st.WriteAgentAccount(ctx, sec, nil, o.n(3) == 0)
			return name("WriteAgentAccount") + d.err(err) + flag(a.Default, nil)
		}
		return name("PutSecret") + d.err(st.PutSecret(ctx, sec))
	case 37:
		if o.n(3) == 0 {
			return name("DeleteAgentAccount") + d.err(st.DeleteAgentAccount(ctx, d.id("o", o.n(2)), []string{"x", "y"}[o.n(2)]+"/"+[]string{"a", "B", "c_1"}[o.n(3)]))
		}
		return name("DeleteSecret") + d.err(st.DeleteSecret(ctx, d.id("o", o.n(2)), []string{"a", "B", "c_1"}[o.n(3)]))
	case 38:
		sn := store.Snapshot{ID: d.id("sn", o.n(5)), OwnerID: d.id("o", o.n(2)), Name: d.id("nm", o.n(3)), NodeID: d.id("n", o.n(2)),
			Shared: o.n(2) == 1, Runtime: "local", TemplateID: d.id("t", 0), RootOnly: o.n(2) == 1, State: "creating", CreatedAt: d.time(o)}
		return name("CreateSnapshot") + d.err(st.CreateSnapshot(ctx, sn, o.n(4)))
	case 39:
		sn := store.Snapshot{ID: d.id("sn", o.n(5)), State: []string{"ready", "error"}[o.n(2)], Error: "e", SizeBytes: int64(o.n(9)), VCPUs: 1, Config: "{}"}
		return name("FinishSnapshot") + d.err(st.FinishSnapshot(ctx, sn))
	case 40:
		sn, err := st.GetSnapshot(ctx, d.id("o", o.n(2)), d.id([]string{"sn", "nm"}[o.n(2)], o.n(5)))
		return name("GetSnapshot") + d.err(err) + show(normSnapshot(sn))
	case 42, 43:
		return d.guard(ctx, o)
	case 41:
		return name("DeleteSnapshot") + d.err(st.DeleteSnapshot(ctx, d.id("sn", o.n(5))))
	default:
		key, a, b := d.id("set", o.n(2)), strconv.Itoa(o.n(3)), strconv.Itoa(o.n(3))
		switch o.n(4) {
		case 0:
			return name("SetSettingIfAbsent") + flag(st.SetSettingIfAbsent(ctx, key, a))
		case 1:
			return name("SetSetting") + d.err(st.SetSetting(ctx, key, a))
		case 2:
			return name("SwapSetting") + flag(st.SwapSetting(ctx, key, a, b))
		}
		v, err := st.GetSetting(ctx, key)
		return name("GetSetting") + d.err(err) + v
	}
}

func (d *differ) usage(l []store.UsageEvent) string {
	return mine(d, l, func(e store.UsageEvent) string { return e.SandboxID }, func(e store.UsageEvent) store.UsageEvent {
		e.ID, e.At = 0, normTime(e.At)
		return e
	})
}

// state renders everything of this differ the store holds.
func (d *differ) state(ctx context.Context) string {
	var b strings.Builder
	keys, err := d.st.ListAPIKeys(ctx)
	fmt.Fprintln(&b, "keys", d.err(err), mine(d, keys, func(k store.APIKey) string { return k.ID }, normKey))
	for _, state := range []int{store.SecretsUnmatched, store.SecretsBehind} {
		l, err := d.st.ListSecretState(ctx, state)
		fmt.Fprintln(&b, "secret state", state, d.err(err), mine(d, l, func(s store.Sandbox) string { return s.ID }, func(s store.Sandbox) store.Sandbox { return store.Sandbox{ID: s.ID} }))
	}
	for i := range 2 {
		accounts, err := d.st.ListAgentAccounts(ctx, d.id("o", i))
		fmt.Fprintln(&b, "accounts", d.err(err))
		for _, a := range accounts {
			fmt.Fprintln(&b, a.Default, show(normSecret(a.Secret)))
		}
	}
	for _, name := range []string{"a", "B", "c_1"} {
		ro, err := d.st.SecretRollout(ctx, d.id("o", 0), name, 100)
		fmt.Fprintln(&b, "rollout", name, d.err(err), show(ro))
	}
	secrets, err := d.st.ListSecrets(ctx, "")
	fmt.Fprintln(&b, "secrets", d.err(err), mine(d, secrets, func(s store.Secret) string { return s.OwnerID }, normSecret))
	snaps, err := d.st.ListSnapshots(ctx, "")
	fmt.Fprintln(&b, "snapshots", d.err(err), mine(d, snaps, func(s store.Snapshot) string { return s.ID }, normSnapshot))
	nodes, err := d.st.ListNodes(ctx)
	fmt.Fprintln(&b, "nodes", d.err(err), mine(d, nodes, func(n store.Node) string { return n.ID }, normNode))
	tpls, err := d.st.ListTemplates(ctx)
	fmt.Fprintln(&b, "templates", d.err(err), mine(d, tpls, func(t store.Template) string { return t.ID }, func(t store.Template) store.Template {
		t.CreatedAt = normTime(t.CreatedAt)
		return t
	}))
	sbs, err := d.st.ListSandboxes(ctx, "")
	fmt.Fprintln(&b, "sandboxes", d.err(err), mine(d, sbs, func(s store.Sandbox) string { return s.ID }, normSandbox))
	fmt.Fprintln(&b, "lists", d.lists(ctx, sbs))
	use, err := d.st.ListUsage(ctx, "")
	fmt.Fprintln(&b, "usage", d.err(err), d.usage(use))
	joins, err := d.st.ListJoinTokens(ctx)
	fmt.Fprintln(&b, "joins", d.err(err), mine(d, joins, func(t store.JoinToken) string { return t.ID }, normJoin))
	reps, err := d.st.ListReplicas(ctx, diffBase.Add(20*time.Second))
	fmt.Fprintln(&b, "replicas", d.err(err), mine(d, reps, func(r store.Replica) string { return r.ID }, normReplica))
	return b.String()
}

// lists compares the reads of a part of the sandboxes with the list of all.
func (d *differ) lists(ctx context.Context, all []store.Sandbox) string {
	perNode, owned := map[string]int{}, map[string][]string{}
	nodes := map[string]int{}
	for _, sb := range all {
		if !strings.HasPrefix(sb.ID, d.prefix) || !strings.HasPrefix(sb.NodeID, d.prefix) {
			continue
		}
		nodes[sb.NodeID]++
		if sb.State != "lost" {
			perNode[sb.NodeID]++
		}
	}
	for _, sb := range all {
		if strings.HasPrefix(sb.OwnerID, d.prefix) {
			owned[sb.OwnerID] = append(owned[sb.OwnerID], sb.ID)
		}
	}
	counts, err := d.st.LoadByNode(ctx)
	if err != nil {
		return d.err(err)
	}
	for id, n := range nodes {
		if counts[id].Sandboxes != perNode[id] {
			return fmt.Sprintf("FAILED node counts %d, not %d", counts[id].Sandboxes, perNode[id])
		}
		if on, err := d.st.ListNodeSandboxes(ctx, id); err != nil || len(on) != n {
			return fmt.Sprintf("FAILED node holds %d, not %d: %v", len(on), n, err)
		}
	}
	for owner, want := range owned {
		var got []string
		for q := (store.SandboxPage{OwnerID: owner, Limit: 2}); ; {
			page, err := d.st.ListSandboxPage(ctx, q)
			if err != nil || len(got) > len(want) {
				return fmt.Sprintf("FAILED pages: %v", err)
			}
			if len(page) == 0 {
				break
			}
			for _, sb := range page {
				got = append(got, sb.ID)
				q.After = store.SandboxCursor{CreatedAt: sb.CreatedAt, ID: sb.ID}
			}
		}
		if !slices.Equal(got, want) {
			return fmt.Sprintf("FAILED pages have %d of %d sandboxes, or another order", len(got), len(want))
		}
	}
	return "ok"
}

// run applies the whole sequence and returns one line per answer.
func (d *differ) run(ctx context.Context, ops []byte) []string {
	if err := d.seed(ctx); err != nil {
		return []string{"seed: FAILED " + err.Error()}
	}
	o := &opBytes{b: ops}
	var out []string
	for len(o.b) > 0 {
		out = append(out, strings.ReplaceAll(d.step(ctx, o), d.prefix, ""))
	}
	return append(out, strings.Split(strings.TrimSpace(strings.ReplaceAll(d.state(ctx), d.prefix, "")), "\n")...)
}

// diffTraces fails at the first answer that is not the same.
func diffTraces(t testing.TB, what string, want, got []string) {
	t.Helper()
	for i, line := range want {
		if strings.Contains(line, "FAILED") {
			t.Fatalf("answer %d failed: %s", i, line)
		}
		if i >= len(got) || got[i] != line {
			g := "(nothing)"
			if i < len(got) {
				g = got[i]
			}
			t.Fatalf("answer %d differs after:\n  %s\nmemory: %s\n%s: %s", i, strings.Join(want[max(0, i-12):i], "\n  "), line, what, g)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%s gave %d answers, memory %d", what, len(got), len(want))
	}
}

// openDiffPostgres also returns a function that empties the tables.
func openDiffPostgres(t testing.TB) (fullStore, func()) {
	t.Helper()
	dsn := postgresSchema(t)
	s, err := store.OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	return s, func() {
		if _, err := raw.Exec("TRUNCATE api_keys, nodes, templates, sandboxes, usage_events, replicas, leases, rate_windows, node_routes, settings, join_tokens, secrets, secret_uses, agent_defaults, snapshots, owners, owner_starts, owner_requests CASCADE"); err != nil {
			panic(err)
		}
	}
}

var diffPrefix atomic.Int64

func nextPrefix() string { return fmt.Sprintf("x%dx", diffPrefix.Add(1)) }

func randomOps(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, 0x5b))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// FuzzStoresAgree: one sequence, one caller, every store. Postgres takes part
// when SAFEPIT_TEST_POSTGRES_DSN is set.
func FuzzStoresAgree(f *testing.F) {
	for seed := range uint64(12) {
		f.Add(randomOps(seed, 400))
	}
	dir := f.TempDir()
	lite, err := store.OpenSQLite(filepath.Join(dir, "0.db"))
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { lite.Close() })
	var pg fullStore
	var empty func()
	if os.Getenv("SAFEPIT_TEST_POSTGRES_DSN") != "" {
		pg, empty = openDiffPostgres(f)
	}
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 2000 {
			t.Skip()
		}
		ctx, prefix := context.Background(), nextPrefix()
		if n := diffPrefix.Load(); n%300 == 0 { // keep the lists short
			next, err := store.OpenSQLite(filepath.Join(dir, strconv.FormatInt(n, 10)+".db"))
			if err != nil {
				t.Fatal(err)
			}
			lite.Close()
			lite = next
			if pg != nil {
				empty()
			}
		}
		want := (&differ{st: store.NewMemory(), prefix: prefix}).run(ctx, ops)
		diffTraces(t, "sqlite", want, (&differ{st: lite, prefix: prefix}).run(ctx, ops))
		if pg != nil {
			diffTraces(t, "postgres", want, (&differ{st: pg, prefix: prefix}).run(ctx, ops))
		}

		path := filepath.Join(t.TempDir(), "store.json")
		file, err := store.OpenFile(path)
		if err != nil {
			t.Fatal(err)
		}
		d := &differ{st: file, prefix: prefix}
		diffTraces(t, "file", want, d.run(ctx, ops))
		before := d.state(ctx)
		if d.st, err = store.OpenFile(path); err != nil {
			t.Fatal(err)
		}
		// Replicas, the last line, live only as long as the process.
		cut := func(s string) string { return s[:strings.Index(s, "\nreplicas ")] }
		if after := d.state(ctx); cut(after) != cut(before) {
			t.Fatalf("the file store changed when reopened\nbefore: %s\nafter: %s", before, after)
		}
	})
}

// uses are some that are true, and some that aren't.
func (d *differ) uses(ctx context.Context, st store.Store, o *opBytes) (out []store.SecretUse) {
	owner := d.id("o", o.n(2))
	for i, name := range []string{"a", "B", "c_1"} {
		if o.n(4) <= i {
			continue
		}
		u := store.SecretUse{Name: name, Version: int64(o.n(3)) - 1, Error: []string{"", "no"}[o.n(2)]}
		real := o.n(3) > 0
		all, _ := st.ListSecrets(ctx, owner)
		for _, sec := range all {
			if sec.Name == name && real {
				u.Version, u.WrittenAt = sec.Version, sec.UpdatedAt
			}
		}
		out = append(out, u)
	}
	return out
}

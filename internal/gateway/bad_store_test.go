package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// badStore is a store whose methods fail when a test says so. A rule gets the
// number of the call since it was set, from 1, and may do something first. What
// it returns is the answer; after nil the call goes on.
type badStore struct {
	*store.Memory
	mu    sync.Mutex
	rules map[string]func(n int) error
	calls map[string]int
}

func newBadStore() *badStore {
	return &badStore{Memory: store.NewMemory(), rules: map[string]func(int) error{}, calls: map[string]int{}}
}

func (b *badStore) on(method string, rule func(n int) error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rules[method], b.calls[method] = rule, 0
}

// breaks makes the calls of method fail from the given one on.
func (b *badStore) breaks(method string, from int) {
	b.on(method, func(n int) error {
		if n >= from {
			return errChaos
		}
		return nil
	})
}

// mend ends all the rules.
func (b *badStore) mend() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rules = map[string]func(int) error{}
}

func (b *badStore) called(method string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[method]
}

func (b *badStore) hit(method string) error {
	b.mu.Lock()
	b.calls[method]++
	n, rule := b.calls[method], b.rules[method]
	b.mu.Unlock()
	if rule == nil {
		return nil
	}
	return rule(n)
}

func badDo[T any](b *badStore, method string, call func() (T, error)) (T, error) {
	if err := b.hit(method); err != nil {
		var zero T
		return zero, err
	}
	return call()
}

func (b *badStore) GetNode(ctx context.Context, id string) (store.Node, error) {
	return badDo(b, "GetNode", func() (store.Node, error) { return b.Memory.GetNode(ctx, id) })
}
func (b *badStore) ListNodes(ctx context.Context) ([]store.Node, error) {
	return badDo(b, "ListNodes", func() ([]store.Node, error) { return b.Memory.ListNodes(ctx) })
}
func (b *badStore) UpsertNode(ctx context.Context, n store.Node) error {
	return cmpErr(b.hit("UpsertNode"), func() error { return b.Memory.UpsertNode(ctx, n) })
}
func (b *badStore) UpsertNodeIfNotRevoked(ctx context.Context, n, read store.Node) (bool, error) {
	return badDo(b, "UpsertNodeIfNotRevoked", func() (bool, error) { return b.Memory.UpsertNodeIfNotRevoked(ctx, n, read) })
}
func (b *badStore) ClearNodeTokenRotation(ctx context.Context, id string) error {
	return cmpErr(b.hit("ClearNodeTokenRotation"), func() error { return b.Memory.ClearNodeTokenRotation(ctx, id) })
}
func (b *badStore) GetTemplate(ctx context.Context, id string) (store.Template, error) {
	return badDo(b, "GetTemplate", func() (store.Template, error) { return b.Memory.GetTemplate(ctx, id) })
}
func (b *badStore) GetSandbox(ctx context.Context, id string) (store.Sandbox, error) {
	return badDo(b, "GetSandbox", func() (store.Sandbox, error) { return b.Memory.GetSandbox(ctx, id) })
}
func (b *badStore) UpdateSandbox(ctx context.Context, sb store.Sandbox, evs ...store.Event) error {
	return cmpErr(b.hit("UpdateSandbox"), func() error { return b.Memory.UpdateSandbox(ctx, sb, evs...) })
}
func (b *badStore) RecordSandbox(ctx context.Context, sb store.Sandbox, use store.UsageEvent, evs ...store.Event) error {
	return cmpErr(b.hit("UpdateSandbox"), func() error { return b.Memory.RecordSandbox(ctx, sb, use, evs...) })
}
func (b *badStore) EndSandbox(ctx context.Context, id string, end store.SandboxEnd, evs ...store.Event) error {
	return cmpErr(b.hit("DeleteSandbox"), func() error { return b.Memory.EndSandbox(ctx, id, end, evs...) })
}
func (b *badStore) DeleteSandbox(ctx context.Context, id string, evs ...store.Event) error {
	return cmpErr(b.hit("DeleteSandbox"), func() error { return b.Memory.DeleteSandbox(ctx, id, evs...) })
}
func (b *badStore) CreateSandboxWithQuota(ctx context.Context, sb store.Sandbox, q store.Quota) error {
	return cmpErr(b.hit("CreateSandbox"), func() error { return b.Memory.CreateSandboxWithQuota(ctx, sb, q) })
}
func (b *badStore) SetSandboxEgress(ctx context.Context, id, policy string, uses ...store.SecretUse) error {
	return cmpErr(b.hit("SetSandboxEgress"), func() error { return b.Memory.SetSandboxEgress(ctx, id, policy, uses...) })
}
func (b *badStore) RevokeDesktopLinks(ctx context.Context, id string) error {
	return cmpErr(b.hit("RevokeDesktopLinks"), func() error { return b.Memory.RevokeDesktopLinks(ctx, id) })
}
func (b *badStore) CreateSnapshot(ctx context.Context, sn store.Snapshot, limit int, evs ...store.Event) error {
	return cmpErr(b.hit("CreateSnapshot"), func() error { return b.Memory.CreateSnapshot(ctx, sn, limit, evs...) })
}
func (b *badStore) FinishSnapshot(ctx context.Context, sn store.Snapshot, evs ...func(store.Snapshot) store.Event) error {
	return cmpErr(b.hit("FinishSnapshot"), func() error { return b.Memory.FinishSnapshot(ctx, sn, evs...) })
}
func (b *badStore) DeleteSnapshot(ctx context.Context, id string, evs ...store.Event) error {
	return cmpErr(b.hit("DeleteSnapshot"), func() error { return b.Memory.DeleteSnapshot(ctx, id, evs...) })
}
func (b *badStore) ListSnapshots(ctx context.Context, owner string) ([]store.Snapshot, error) {
	return badDo(b, "ListSnapshots", func() ([]store.Snapshot, error) { return b.Memory.ListSnapshots(ctx, owner) })
}
func (b *badStore) CreateAccessRequest(ctx context.Context, ar store.AccessRequest, limit int, evs ...store.Event) (store.AccessRequest, bool, error) {
	if err := b.hit("CreateAccessRequest"); err != nil {
		return store.AccessRequest{}, false, err
	}
	return b.Memory.CreateAccessRequest(ctx, ar, limit, evs...)
}
func (b *badStore) GetAccessRequest(ctx context.Context, id string) (store.AccessRequest, error) {
	return badDo(b, "GetAccessRequest", func() (store.AccessRequest, error) { return b.Memory.GetAccessRequest(ctx, id) })
}
func (b *badStore) ListAccessRequests(ctx context.Context, q store.AccessRequestQuery) ([]store.AccessRequest, error) {
	return badDo(b, "ListAccessRequests", func() ([]store.AccessRequest, error) { return b.Memory.ListAccessRequests(ctx, q) })
}
func (b *badStore) DecideAccessRequest(ctx context.Context, id, state string, at time.Time, evs ...store.Event) error {
	return cmpErr(b.hit("DecideAccessRequest"), func() error { return b.Memory.DecideAccessRequest(ctx, id, state, at, evs...) })
}
func (b *badStore) AcquireLease(ctx context.Context, name, holder string, ttl time.Duration, now time.Time) (bool, error) {
	return badDo(b, "AcquireLease", func() (bool, error) { return b.Memory.AcquireLease(ctx, name, holder, ttl, now) })
}
func (b *badStore) RenewLease(ctx context.Context, name, holder string, ttl time.Duration, now time.Time) (bool, error) {
	return badDo(b, "RenewLease", func() (bool, error) { return b.Memory.RenewLease(ctx, name, holder, ttl, now) })
}
func (b *badStore) ReleaseLease(ctx context.Context, name, holder string) error {
	return cmpErr(b.hit("ReleaseLease"), func() error { return b.Memory.ReleaseLease(ctx, name, holder) })
}
func (b *badStore) HeartbeatReplica(ctx context.Context, id string, at time.Time) error {
	return cmpErr(b.hit("HeartbeatReplica"), func() error { return b.Memory.HeartbeatReplica(ctx, id, at) })
}
func (b *badStore) RegisterReplica(ctx context.Context, r store.Replica, stale time.Time) error {
	return cmpErr(b.hit("RegisterReplica"), func() error { return b.Memory.RegisterReplica(ctx, r, stale) })
}
func (b *badStore) ListReplicas(ctx context.Context, live time.Time) ([]store.Replica, error) {
	return badDo(b, "ListReplicas", func() ([]store.Replica, error) { return b.Memory.ListReplicas(ctx, live) })
}
func (b *badStore) RenewCall(ctx context.Context, id, token string, until time.Time) error {
	return cmpErr(b.hit("RenewCall"), func() error { return b.Memory.RenewCall(ctx, id, token, until) })
}

func (b *badStore) CountSandboxesByNode(ctx context.Context) (map[string]int, error) {
	return badDo(b, "CountSandboxesByNode", func() (map[string]int, error) { return b.Memory.CountSandboxesByNode(ctx) })
}
func (b *badStore) ListSandboxes(ctx context.Context, owner string) ([]store.Sandbox, error) {
	return badDo(b, "ListSandboxes", func() ([]store.Sandbox, error) { return b.Memory.ListSandboxes(ctx, owner) })
}
func (b *badStore) PutSecret(ctx context.Context, sec store.Secret) error {
	return cmpErr(b.hit("PutSecret"), func() error { return b.Memory.PutSecret(ctx, sec) })
}
func (b *badStore) GetAuthProfile(ctx context.Context, owner, agent string) (store.AuthProfile, error) {
	return badDo(b, "GetAuthProfile", func() (store.AuthProfile, error) { return b.Memory.GetAuthProfile(ctx, owner, agent) })
}
func (b *badStore) DeleteAuthProfile(ctx context.Context, owner, agent string, force bool) error {
	return cmpErr(b.hit("DeleteAuthProfile"), func() error { return b.Memory.DeleteAuthProfile(ctx, owner, agent, force) })
}
func (b *badStore) AcquireAuthLease(ctx context.Context, owner, agent, id string) error {
	return cmpErr(b.hit("AcquireAuthLease"), func() error { return b.Memory.AcquireAuthLease(ctx, owner, agent, id) })
}
func (b *badStore) LookupAPIKey(ctx context.Context, hash string) (store.APIKey, error) {
	return badDo(b, "LookupAPIKey", func() (store.APIKey, error) { return b.Memory.LookupAPIKey(ctx, hash) })
}
func (b *badStore) GetAPIKey(ctx context.Context, id string) (store.APIKey, error) {
	return badDo(b, "GetAPIKey", func() (store.APIKey, error) { return b.Memory.GetAPIKey(ctx, id) })
}
func (b *badStore) ListWebhooks(ctx context.Context, owner string) ([]store.Webhook, error) {
	return badDo(b, "ListWebhooks", func() ([]store.Webhook, error) { return b.Memory.ListWebhooks(ctx, owner) })
}
func (b *badStore) AddDeliveries(ctx context.Context, ds []store.Delivery) error {
	return cmpErr(b.hit("AddDeliveries"), func() error { return b.Memory.AddDeliveries(ctx, ds) })
}
func (b *badStore) DueDeliveries(ctx context.Context, now time.Time, limit int, skip store.DueSkip) ([]store.Delivery, error) {
	return badDo(b, "DueDeliveries", func() ([]store.Delivery, error) { return b.Memory.DueDeliveries(ctx, now, limit, skip) })
}
func (b *badStore) ClaimDelivery(ctx context.Context, d store.Delivery, until time.Time) (bool, error) {
	return badDo(b, "ClaimDelivery", func() (bool, error) { return b.Memory.ClaimDelivery(ctx, d, until) })
}
func (b *badStore) RetryDelivery(ctx context.Context, hook, id string, at time.Time) error {
	return cmpErr(b.hit("RetryDelivery"), func() error { return b.Memory.RetryDelivery(ctx, hook, id, at) })
}

// cmpErr returns err, or what call returns without one.
func cmpErr(err error, call func() error) error {
	if err != nil {
		return err
	}
	return call()
}

// wantFailure sends a request that must fail with code, in words that tell the
// client nothing of the store.
func (s *testServer) wantFailure(code int, key, method, path, body string) {
	s.t.Helper()
	got := s.want(code, key, method, path, body)
	if containsAny(got, "chaos", "10.9.8.7") {
		s.t.Errorf("%s %s: the error of the store is sent to the client: %s", method, path, got)
	}
	if e, ok := proto.ParseError([]byte(got)); !ok || e.Message == "" {
		s.t.Errorf("%s %s: not an error a client can read: %q", method, path, got)
	}
}

// only checks that owner "a" has just the given sandboxes on record.
func (b *badStore) only(t *testing.T, what string, ids ...string) {
	t.Helper()
	l, err := b.Memory.ListSandboxes(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	left := map[string]bool{}
	for _, id := range ids {
		left[id] = true
	}
	for _, sb := range l {
		if !left[sb.ID] || sb.State != proto.StateRunning {
			t.Errorf("%s: %s is on record as %s", what, sb.ID, sb.State)
		}
		delete(left, sb.ID)
	}
	if len(left) > 0 {
		t.Errorf("%s: not on record: %v", what, left)
	}
}

// serveNode serves h and returns its address.
func serveNode(t *testing.T, h http.Handler) string {
	t.Helper()
	return httptestServer(t, h).URL
}

func httptestServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts
}

func containsAny(s string, parts ...string) bool {
	return slices.ContainsFunc(parts, func(p string) bool { return strings.Contains(s, p) })
}

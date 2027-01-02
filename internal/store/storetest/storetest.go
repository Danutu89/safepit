// Package storetest is the conformance suite every store.Store
// implementation must pass: the in-memory/file store and the SQL backends
// (SQLite, Postgres).
package storetest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// Run executes the whole conformance suite against stores created by open.
// Each subtest gets its own fresh store.
func Run(t *testing.T, open func(t *testing.T) store.Store) {
	t.Helper()
	t.Run("APIKeys", func(t *testing.T) { testAPIKeys(t, open(t)) })
	t.Run("Secrets", func(t *testing.T) { testSecrets(t, open(t)) })
	t.Run("AdminTokens", func(t *testing.T) { testAdminTokens(t, open(t)) })
	t.Run("UpdateAPIKey", func(t *testing.T) { testUpdateAPIKey(t, open(t)) })
	t.Run("SecretVersions", func(t *testing.T) { testSecretVersions(t, open(t)) })
	t.Run("Owners", func(t *testing.T) { testOwners(t, open(t)) })
	t.Run("OwnerLimits", func(t *testing.T) { testOwnerLimits(t, open(t)) })
	t.Run("OwnerStorage", func(t *testing.T) { testOwnerStorage(t, open(t)) })
	t.Run("OwnerLimitsConcurrent", func(t *testing.T) { testOwnerLimitsConcurrent(t, open(t)) })
	t.Run("Suspension", func(t *testing.T) { testSuspension(t, open(t)) })
	t.Run("Totals", func(t *testing.T) { testTotals(t, open(t)) })
	t.Run("UsageHours", func(t *testing.T) { testUsageHours(t, open(t)) })
	t.Run("DiskUsage", func(t *testing.T) { testDiskUsage(t, open(t)) })
	t.Run("OwnNodes", func(t *testing.T) { testOwnNodes(t, open(t)) })
	t.Run("OwnSandboxLimit", func(t *testing.T) { testOwnSandboxLimit(t, open(t)) })
	t.Run("Traffic", func(t *testing.T) { testTraffic(t, open(t)) })
	t.Run("JoinOwnNode", func(t *testing.T) { testJoinOwnNode(t, open(t)) })
	t.Run("OwnNodeUsage", func(t *testing.T) { testOwnNodeUsage(t, open(t)) })
	t.Run("DiskUsagePruned", func(t *testing.T) { testDiskUsagePruned(t, open(t)) })
	t.Run("UsagePruned", func(t *testing.T) { testUsagePruned(t, open(t)) })
	t.Run("UsageConcurrent", func(t *testing.T) { testUsageConcurrent(t, open(t)) })
	t.Run("TouchAPIKey", func(t *testing.T) { testTouchAPIKey(t, open(t)) })
	t.Run("SecretUses", func(t *testing.T) { testSecretUses(t, open(t)) })
	t.Run("SecretUsesConcurrent", func(t *testing.T) { testSecretUsesConcurrent(t, open(t)) })
	t.Run("AgentAccounts", func(t *testing.T) { testAgentAccounts(t, open(t)) })
	t.Run("ChangeSandbox", func(t *testing.T) { testChangeSandbox(t, open(t)) })
	t.Run("SandboxRun", func(t *testing.T) { testSandboxRun(t, open(t)) })
	t.Run("Moves", func(t *testing.T) { testMoves(t, open(t)) })
	t.Run("SnapshotKeys", func(t *testing.T) { testSnapshotKeys(t, open(t)) })
	t.Run("Leftovers", func(t *testing.T) { testLeftovers(t, open(t)) })
	t.Run("Sleeps", func(t *testing.T) { testSleeps(t, open(t)) })
	t.Run("BrowserTokens", func(t *testing.T) { testBrowserTokens(t, open(t)) })
	t.Run("BrowserTokensConcurrent", func(t *testing.T) { testBrowserTokensConcurrent(t, open(t)) })
	t.Run("KeyActivity", func(t *testing.T) { testKeyActivity(t, open(t)) })
	t.Run("MoveRequests", func(t *testing.T) { testMoveRequests(t, open(t)) })
	t.Run("Queue", func(t *testing.T) { testQueue(t, open(t)) })
	t.Run("QueueOfASuspendedOwner", func(t *testing.T) { testQueueOfASuspendedOwner(t, open(t)) })
	t.Run("QueueConcurrent", func(t *testing.T) { testQueueConcurrent(t, open(t)) })
	t.Run("Starts", func(t *testing.T) { testStarts(t, open(t)) })
	t.Run("StartsConcurrent", func(t *testing.T) { testStartsConcurrent(t, open(t)) })
	t.Run("QueuedStarts", func(t *testing.T) { testQueuedStarts(t, open(t)) })
	t.Run("SnapshotsOfOwner", func(t *testing.T) { testSnapshotsOfOwner(t, open(t)) })
	t.Run("Requests", func(t *testing.T) { testRequests(t, open(t)) })
	t.Run("GuardDue", func(t *testing.T) { testGuardDue(t, open(t)) })
	t.Run("OwnerCPU", func(t *testing.T) { testOwnerCPU(t, open(t)) })
	t.Run("Events", func(t *testing.T) { testEvents(t, open(t)) })
	t.Run("NodeEvents", func(t *testing.T) { testNodeEvents(t, open(t)) })
	t.Run("EventsPruned", func(t *testing.T) { testEventsPruned(t, open(t)) })
	t.Run("EventsConcurrent", func(t *testing.T) { testEventsConcurrent(t, open(t)) })
	t.Run("Cordon", func(t *testing.T) { testCordon(t, open(t)) })
	t.Run("NodeLabels", func(t *testing.T) { testNodeLabels(t, open(t)) })
	t.Run("OwnerPools", func(t *testing.T) { testOwnerPools(t, open(t)) })
	t.Run("AuthProfiles", func(t *testing.T) { testAuthProfiles(t, open(t)) })
	t.Run("Nodes", func(t *testing.T) { testNodes(t, open(t)) })
	t.Run("Templates", func(t *testing.T) { testTemplates(t, open(t)) })
	t.Run("Sandboxes", func(t *testing.T) { testSandboxes(t, open(t)) })
	t.Run("SandboxLists", func(t *testing.T) { testSandboxLists(t, open(t)) })
	t.Run("NoteStates", func(t *testing.T) { testNoteStates(t, open(t)) })
	t.Run("EgressByNode", func(t *testing.T) { testEgressByNode(t, open(t)) })
	t.Run("MarkSandboxLost", func(t *testing.T) { testMarkSandboxLost(t, open(t)) })
	t.Run("SandboxMetadataFilter", func(t *testing.T) { testSandboxMetadataFilter(t, open(t)) })
	t.Run("Snapshots", func(t *testing.T) { testSnapshots(t, open(t)) })
	t.Run("SnapshotLimitConcurrent", func(t *testing.T) { testSnapshotLimitConcurrent(t, open(t)) })
	t.Run("AccessRequests", func(t *testing.T) { testAccessRequests(t, open(t)) })
	t.Run("AccessRequestsConcurrent", func(t *testing.T) { testAccessRequestsConcurrent(t, open(t)) })
	t.Run("Usage", func(t *testing.T) { testUsage(t, open(t)) })
	t.Run("PruneHistory", func(t *testing.T) { testPruneHistory(t, open(t)) })
	t.Run("Webhooks", func(t *testing.T) { testWebhooks(t, open(t)) })
	t.Run("Deliveries", func(t *testing.T) { testDeliveries(t, open(t)) })
	t.Run("IdempotentCalls", func(t *testing.T) { testIdempotentCalls(t, open(t)) })
	t.Run("SameAnswers", func(t *testing.T) { testSameAnswers(t, open(t)) })
	t.Run("Coordination", func(t *testing.T) { RunCoordination(t, open) })
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantNotFound(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func wantConflict(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("want ErrConflict, got %v", err)
	}
}

func us(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

func testSecrets(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	at := us(time.Now().Add(-time.Hour))
	want := func(owner string, want ...store.Secret) {
		t.Helper()
		got, err := st.ListSecrets(ctx, owner)
		must(t, err)
		if got == nil || !slices.Equal(got, want) {
			t.Fatalf("secrets of %q: got %+v want %+v", owner, got, want)
		}
	}
	want("")
	secret := func(owner, name string) store.Secret {
		return store.Secret{OwnerID: owner, Name: name, Domain: "x.org", Header: "H", Value: "v", Version: 1, CreatedAt: at, UpdatedAt: at}
	}
	a, b, other := secret("o1", "a"), secret("o1", "B"), secret("o2", "a")
	for _, s := range []store.Secret{other, a, b} {
		must(t, st.PutSecret(ctx, s))
	}
	want("", b, a, other) // by bytes, whatever the collation of the database
	want("o1", b, a)
	want("o3")

	a.Domain, a.Header, a.Config, a.Value, a.UpdatedAt = "y.org", "K", `{"c":1}`, "w", at.Add(time.Minute)
	a.Version = 2
	replaced := a
	replaced.CreatedAt = a.UpdatedAt // not what it gets
	must(t, st.PutSecret(ctx, replaced))
	want("", b, a, other)

	wantNotFound(t, st.DeleteSecret(ctx, "o1", "nope"))
	wantNotFound(t, st.DeleteSecret(ctx, "o2", "B"))
	must(t, st.DeleteSecret(ctx, "o1", "a"))
	wantNotFound(t, st.DeleteSecret(ctx, "o1", "a"))
	want("", b, other)
}

func testAPIKeys(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()

	created := us(time.Now())
	k := store.APIKey{
		ID: "k1", OwnerID: "o1", Name: "ci", Hash: store.HashKey("sp_secret1"),
		Prefix: "sp_secret1", CreatedAt: created,
	}
	must(t, st.CreateAPIKey(ctx, k))
	wantConflict(t, st.CreateAPIKey(ctx, k))

	got, err := st.LookupAPIKey(ctx, k.Hash)
	must(t, err)
	if got.ID != k.ID || got.OwnerID != k.OwnerID || got.Name != k.Name || got.Prefix != k.Prefix || !got.CreatedAt.Equal(k.CreatedAt) {
		t.Fatalf("lookup: got %+v want %+v", got, k)
	}
	if _, err := st.LookupAPIKey(ctx, store.HashKey("missing")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing key: %v", err)
	}

	// A default CreatedAt is filled in.
	k2 := store.APIKey{ID: "k2", OwnerID: "o2", Name: "dev", Hash: store.HashKey("sp_secret2")}
	must(t, st.CreateAPIKey(ctx, k2))
	got2, err := st.LookupAPIKey(ctx, k2.Hash)
	must(t, err)
	if got2.CreatedAt.IsZero() {
		t.Fatal("CreatedAt not defaulted")
	}

	// Revoked keys are not valid for authentication.
	revokedAt := us(time.Now())
	k3 := store.APIKey{
		ID: "k3", OwnerID: "o1", Name: "old", Hash: store.HashKey("sp_secret3"),
		CreatedAt: created, RevokedAt: &revokedAt,
	}
	must(t, st.CreateAPIKey(ctx, k3))
	if _, err := st.LookupAPIKey(ctx, k3.Hash); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoked key lookup: %v", err)
	}

	// Revoking takes effect at the next lookup and keeps the first time.
	must(t, st.RevokeAPIKey(ctx, "k1", revokedAt))
	must(t, st.RevokeAPIKey(ctx, "k1", revokedAt.Add(time.Hour)))
	wantNotFound(t, st.RevokeAPIKey(ctx, "missing", revokedAt))
	if _, err := st.LookupAPIKey(ctx, k.Hash); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("lookup after revoke: %v", err)
	}
	if _, err := st.LookupAPIKey(ctx, k2.Hash); err != nil {
		t.Fatalf("another key after revoke: %v", err)
	}
	got, err = st.GetAPIKey(ctx, "k1")
	must(t, err)
	if got.Hash != k.Hash || got.RevokedAt == nil || !got.RevokedAt.Equal(revokedAt) {
		t.Fatalf("revoked key: %+v", got)
	}
	_, err = st.GetAPIKey(ctx, "missing")
	wantNotFound(t, err)

	// The policy is replaced on its own, also on a revoked key.
	k4 := store.APIKey{
		ID: "k4", OwnerID: "o3", Name: "agent", Hash: store.HashKey("sp_secret4"),
		Policy: `{"max_concurrent":2}`, SandboxID: "sb1", ParentID: "k1", CreatedAt: us(time.Now().Add(time.Hour)),
	}
	must(t, st.CreateAPIKey(ctx, k4))
	got, err = st.LookupAPIKey(ctx, k4.Hash)
	must(t, err)
	if got.Policy != k4.Policy || got.SandboxID != "sb1" || got.ParentID != "k1" {
		t.Fatalf("key with a policy: %+v", got)
	}
	must(t, st.SetAPIKeyPolicy(ctx, "k4", `{"max_concurrent":3}`))
	got, err = st.GetAPIKey(ctx, "k4")
	must(t, err)
	if got.Policy != `{"max_concurrent":3}` || got.SandboxID != "sb1" || got.Hash != k4.Hash || got.RevokedAt != nil {
		t.Fatalf("key after a policy change: %+v", got)
	}
	must(t, st.SetAPIKeyPolicy(ctx, "k1", "{}"))
	wantNotFound(t, st.SetAPIKeyPolicy(ctx, "missing", "{}"))
	if got, err = st.GetAPIKey(ctx, "k1"); err != nil || got.RevokedAt == nil {
		t.Fatalf("a policy change brought back a revoked key: %+v %v", got, err)
	}

	// The list has the revoked keys too, oldest first.
	list, err := st.ListAPIKeys(ctx)
	must(t, err)
	var ids []string
	for _, k := range list {
		ids = append(ids, fmt.Sprint(k.ID, k.RevokedAt != nil))
	}
	if fmt.Sprint(ids) != "[k1true k3true k2false k4false]" {
		t.Fatalf("list: %v", ids)
	}
}

func testNodes(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	wantNotFound(t, func() error { _, err := st.GetNode(ctx, "missing"); return err }())

	t0 := us(time.Now().Add(-time.Minute))
	n := store.Node{
		ID: "n2", URL: "http://10.0.0.2:7070", Runtime: "firecracker", Capacity: 4,
		TokenHash: store.HashKey("tok"), TokenEnc: "enc-tok", State: "ready", Sandboxes: 1, Version: "0.1.0",
		CPUTemplate: "T2", SnapshotsShared: true,
		TokenIssuedAt: t0, PendingTokenHash: store.HashKey("pending-tok"), PendingTokenEnc: "enc-pending",
		PendingTokenIssuedAt: t0, TokenRotate: true,
		LastHeartbeat: t0, CreatedAt: t0, Features: "resources", Resources: `{"memory_mib":16000,"cpus":8}`,
	}
	must(t, st.UpsertNode(ctx, n))
	n1 := store.Node{ID: "n1", URL: "", Runtime: "local", Capacity: 0, TokenHash: store.HashKey("tok2"), State: "ready", CreatedAt: t0}
	must(t, st.UpsertNode(ctx, n1))

	got, err := st.GetNode(ctx, "n2")
	must(t, err)
	if got.URL != n.URL || got.Runtime != n.Runtime || got.Capacity != n.Capacity ||
		got.TokenHash != n.TokenHash || got.TokenEnc != n.TokenEnc || got.State != n.State || got.Sandboxes != n.Sandboxes ||
		got.Version != n.Version || got.CPUTemplate != "T2" || !got.SnapshotsShared ||
		got.PendingTokenHash != n.PendingTokenHash || got.PendingTokenEnc != n.PendingTokenEnc ||
		!got.TokenIssuedAt.Equal(n.TokenIssuedAt) || !got.PendingTokenIssuedAt.Equal(n.PendingTokenIssuedAt) || !got.TokenRotate ||
		got.Features != n.Features || got.Resources != n.Resources ||
		!got.LastHeartbeat.Equal(n.LastHeartbeat) || !got.CreatedAt.Equal(n.CreatedAt) {
		t.Fatalf("get node: got %+v want %+v", got, n)
	}

	// Heartbeat update: fields change, CreatedAt is preserved when omitted.
	hb := us(time.Now())
	n2 := got
	n2.Capacity = 8
	n2.State = "draining"
	n2.Sandboxes = 3
	n2.LastHeartbeat = hb
	n2.CPUTemplate = "T2S"
	n2.SnapshotsShared = false
	n2.Resources = ""
	n2.CreatedAt = time.Time{}
	must(t, st.UpsertNode(ctx, n2))
	got2, err := st.GetNode(ctx, "n2")
	must(t, err)
	if got2.Capacity != 8 || got2.State != "draining" || got2.Sandboxes != 3 || !got2.LastHeartbeat.Equal(hb) ||
		got2.CPUTemplate != "T2S" || got2.SnapshotsShared || got2.Resources != "" {
		t.Fatalf("updated node: %+v", got2)
	}
	if !got2.CreatedAt.Equal(t0) {
		t.Fatalf("CreatedAt not preserved: got %v want %v", got2.CreatedAt, t0)
	}

	list, err := st.ListNodes(ctx)
	must(t, err)
	if len(list) != 2 || list[0].ID != "n1" || list[1].ID != "n2" {
		t.Fatalf("list nodes: %+v", list)
	}
}

func testTemplates(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	wantNotFound(t, func() error { _, err := st.GetTemplate(ctx, "missing"); return err }())

	t0 := us(time.Now())
	tpl := store.Template{
		ID: "base", Name: "Base image", RootfsKey: "templates/base/rootfs.ext4",
		KernelKey: "templates/base/vmlinux", SnapshotKey: "templates/base/snap/",
		VCPUs: 2, MemoryMiB: 1024, CreatedAt: t0,
	}
	must(t, st.UpsertTemplate(ctx, tpl))
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "node22", Name: "Node", RootfsKey: "r", KernelKey: "k", CreatedAt: t0}))
	got, err := st.GetTemplate(ctx, "base")
	must(t, err)
	if got.Name != tpl.Name || got.RootfsKey != tpl.RootfsKey || got.KernelKey != tpl.KernelKey ||
		got.SnapshotKey != tpl.SnapshotKey || got.VCPUs != tpl.VCPUs || got.MemoryMiB != tpl.MemoryMiB ||
		!got.CreatedAt.Equal(tpl.CreatedAt) {
		t.Fatalf("get template: got %+v want %+v", got, tpl)
	}

	// Upsert updates an existing template.
	tpl.Name = "Base v2"
	tpl.VCPUs = 4
	must(t, st.UpsertTemplate(ctx, tpl))
	got, _ = st.GetTemplate(ctx, "base")
	if got.Name != "Base v2" || got.VCPUs != 4 {
		t.Fatalf("updated template: %+v", got)
	}
	list, err := st.ListTemplates(ctx)
	must(t, err)
	if len(list) != 2 || list[0].ID != "base" || list[1].ID != "node22" {
		t.Fatalf("list templates: %+v", list)
	}
}

func testMarkSandboxLost(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base", RootfsKey: "r", KernelKey: "k"}))
	must(t, st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready"}))
	old := us(time.Now().Add(-time.Hour))
	exp := us(time.Now().Add(time.Hour))
	for state, want := range map[string]bool{
		"running": true, "paused": true, "hibernated": true,
		"creating": false, "error": false, "lost": false,
	} {
		sb := store.Sandbox{
			ID: state, OwnerID: "o1", TemplateID: "base", NodeID: "n1", Runtime: "local", State: state,
			CreatedAt: old, UpdatedAt: old, ExpiresAt: &exp, Metadata: map[string]string{"k": "v"}, PreviewAuth: "token",
		}
		must(t, st.CreateSandbox(ctx, sb))
		before := time.Now().Add(-time.Second)
		ok, err := st.MarkSandboxLost(ctx, state, "it stopped")
		if err != nil || ok != want {
			t.Errorf("mark a %s sandbox lost: %v %v, want %v", state, ok, err, want)
		}
		got, err := st.GetSandbox(ctx, state)
		must(t, err)
		if !want {
			if got.State != state || got.StateReason != "" {
				t.Errorf("a %s sandbox became %s (%s)", state, got.State, got.StateReason)
			}
			continue
		}
		if got.State != "lost" || got.UpdatedAt.Before(before) || got.OwnerID != "o1" || got.NodeID != "n1" ||
			got.PreviewAuth != "token" || got.Metadata["k"] != "v" || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) {
			t.Errorf("lost sandbox = %+v", got)
		}
		update := got
		update.StateReason = "another"
		must(t, st.UpdateSandbox(ctx, update))
		if got, err = st.GetSandbox(ctx, state); err != nil || got.StateReason != "it stopped" {
			t.Errorf("reason = %q, %v; want the one it was marked with", got.StateReason, err)
		}
	}
	must(t, st.DeleteSandbox(ctx, "running"))
	for _, id := range []string{"running", "missing"} {
		if ok, err := st.MarkSandboxLost(ctx, id, ""); err != nil || ok {
			t.Errorf("mark %s after delete: %v %v", id, ok, err)
		}
	}
}

func testSandboxes(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	wantNotFound(t, func() error { _, err := st.GetSandbox(ctx, "missing"); return err }())
	if l, err := st.GetSandboxes(ctx, []string{"missing"}); err != nil || len(l) != 0 {
		t.Fatalf("%+v %v", l, err)
	}
	if l, err := st.GetSandboxes(ctx, nil); err != nil || len(l) != 0 {
		t.Fatalf("%+v %v", l, err)
	}
	wantNotFound(t, st.DeleteSandbox(ctx, "missing"))
	wantNotFound(t, st.UpdateSandbox(ctx, store.Sandbox{ID: "missing"}))

	base := us(time.Now().Add(-time.Hour))
	// Parent rows the SQL schemas' foreign keys expect (templates, nodes,
	// parent_id); a soft-deleted parent sandbox is not listed.
	past := base
	must(t, st.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base", RootfsKey: "r", KernelKey: "k", CreatedAt: base}))
	must(t, st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready", CreatedAt: base}))
	must(t, st.CreateSandbox(ctx, store.Sandbox{
		ID: "parent", OwnerID: "p", TemplateID: "base", NodeID: "n1", Runtime: "local",
		State: "destroyed", CreatedAt: base, DeletedAt: &past,
	}))
	exp := us(time.Now().Add(2 * time.Hour))
	s1 := store.Sandbox{
		ID: "s1", OwnerID: "o1", TemplateID: "base", NodeID: "n1", Runtime: "local",
		State: "running", Metadata: map[string]string{"task": "fix-1"}, CreatedAt: base,
		ExpiresAt: &exp, PreviewAuth: "token",
		APIKeyID: "k1", EgressPolicy: `{"allow_domains":["a.example"]}`, IdlePauseSec: 60, IdleDeleteSec: 600,
	}
	must(t, st.CreateSandbox(ctx, s1))
	wantConflict(t, st.CreateSandbox(ctx, s1))

	got, err := st.GetSandbox(ctx, "s1")
	must(t, err)
	if got.OwnerID != "o1" || got.TemplateID != "base" || got.NodeID != "n1" || got.Runtime != "local" ||
		got.State != "running" || !got.CreatedAt.Equal(s1.CreatedAt) || got.UpdatedAt.IsZero() ||
		!maps.Equal(got.Metadata, s1.Metadata) || got.DeletedAt != nil ||
		got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) || got.PreviewAuth != "token" ||
		got.APIKeyID != "k1" || got.EgressPolicy != s1.EgressPolicy || got.IdlePauseSec != 60 || got.IdleDeleteSec != 600 {
		t.Fatalf("get sandbox: %+v", got)
	}
	many, err := st.GetSandboxes(ctx, []string{"missing", "s1", "parent"}) // the last one is deleted
	must(t, err)
	if len(many) != 1 || !reflect.DeepEqual(many[0], got) {
		t.Fatalf("get sandboxes: %+v, want %+v", many, got)
	}
	// Returned metadata is a copy.
	got.Metadata["task"], many[0].Metadata["task"] = "mutated", "mutated"
	gotAgain, _ := st.GetSandbox(ctx, "s1")
	if gotAgain.Metadata["task"] != "fix-1" {
		t.Fatalf("metadata escaped: %+v", gotAgain.Metadata)
	}

	// The egress policy has its own write, which UpdateSandbox with a record
	// read earlier (below) must not undo.
	const narrow = `{"allow_domains":[]}`
	must(t, st.SetSandboxEgress(ctx, "s1", narrow))
	wantNotFound(t, st.SetSandboxEgress(ctx, "missing", narrow))
	wantNotFound(t, st.SetSandboxEgress(ctx, "parent", narrow)) // deleted

	// So have the links to the desktop: writing back an old record must not
	// bring revoked ones back.
	must(t, st.RevokeDesktopLinks(ctx, "s1"))
	must(t, st.RevokeDesktopLinks(ctx, "s1"))
	wantNotFound(t, st.RevokeDesktopLinks(ctx, "missing"))
	wantNotFound(t, st.RevokeDesktopLinks(ctx, "parent")) // deleted

	// Update: state/snapshot/metadata/parent change, CreatedAt is preserved.
	oldCreated := got.CreatedAt
	up := gotAgain
	up.State = "paused"
	up.SnapshotKey = "sandboxes/s1/hibernate/"
	up.ParentID = "parent"
	up.Metadata = map[string]string{"task": "fix-2", "env": "staging"}
	up.ExpiresAt = nil
	up.PreviewAuth = "public"
	up.CreatedAt = us(time.Now()) // must be ignored
	up.APIKeyID, up.IdlePauseSec, up.IdleDeleteSec = "k9", 1, 2
	up.VCPUs, up.Suspended, up.FromSnapshot = 9, "node", "snap9"
	must(t, st.UpdateSandbox(ctx, up))
	got, err = st.GetSandbox(ctx, "s1")
	must(t, err)
	if got.State != "paused" || got.SnapshotKey != "sandboxes/s1/hibernate/" || got.ParentID != "parent" ||
		!maps.Equal(got.Metadata, up.Metadata) || !got.CreatedAt.Equal(oldCreated) || got.UpdatedAt.IsZero() ||
		got.ExpiresAt == nil || got.VCPUs != 0 || got.Suspended != "" || got.FromSnapshot != "" || got.PreviewAuth != "public" ||
		got.APIKeyID != "k1" || got.EgressPolicy != narrow || got.IdlePauseSec != 60 || got.IdleDeleteSec != 600 || got.DesktopLinkGen != 2 {
		t.Fatalf("updated sandbox: %+v", got)
	}
	must(t, st.SetSandboxExpiry(ctx, "s1", nil))
	must(t, st.SetSandboxSize(ctx, "s1", 2, 4096, 8192))
	wantNotFound(t, st.SetSandboxExpiry(ctx, "parent", nil)) // deleted
	wantNotFound(t, st.SetSandboxSize(ctx, "missing", 1, 1, 1))
	got, err = st.GetSandbox(ctx, "s1")
	must(t, err)
	if got.ExpiresAt != nil || got.VCPUs != 2 || got.MemoryMiB != 4096 || got.DiskMiB != 8192 {
		t.Fatalf("after a new end and size: %+v", got)
	}

	// Ownership, listing and soft deletion.
	s2 := store.Sandbox{ID: "s2", OwnerID: "o1", TemplateID: "base", NodeID: "n1", Runtime: "local", State: "running", CreatedAt: base.Add(time.Second)}
	s3 := store.Sandbox{ID: "s3", OwnerID: "o2", TemplateID: "base", NodeID: "n1", Runtime: "local", State: "running", CreatedAt: base.Add(2 * time.Second), Metadata: map[string]string{"a": "b"}}
	must(t, st.CreateSandbox(ctx, s2))
	must(t, st.CreateSandbox(ctx, s3))

	list, err := st.ListSandboxes(ctx, "o1")
	must(t, err)
	if len(list) != 2 || list[0].ID != "s1" || list[1].ID != "s2" {
		t.Fatalf("list o1: %+v", list)
	}
	all, err := st.ListSandboxes(ctx, "")
	must(t, err)
	if len(all) != 3 || all[0].ID != "s1" || all[1].ID != "s2" || all[2].ID != "s3" {
		t.Fatalf("list all: %+v", all)
	}

	// The keys bound to a sandbox go with it, the others stay.
	for id, sandbox := range map[string]string{"bound1": "s1", "bound2": "s1", "bound3": "s2", "free": ""} {
		must(t, st.CreateAPIKey(ctx, store.APIKey{ID: id, OwnerID: "o1", Hash: store.HashKey(id), Prefix: "sp_", SandboxID: sandbox}))
	}
	must(t, st.RevokeAPIKey(ctx, "bound2", time.Now()))
	must(t, st.DeleteSandbox(ctx, "s1"))
	wantNotFound(t, func() error { _, err := st.GetSandbox(ctx, "s1"); return err }())
	wantNotFound(t, st.DeleteSandbox(ctx, "s1"))
	for id, gone := range map[string]bool{"bound1": true, "bound2": true, "bound3": false, "free": false} {
		if _, err := st.GetAPIKey(ctx, id); errors.Is(err, store.ErrNotFound) != gone || !gone && err != nil {
			t.Errorf("key %s after its sandbox was deleted: %v, want gone %t", id, err, gone)
		}
	}
	wantNotFound(t, st.UpdateSandbox(ctx, s1))

	list, _ = st.ListSandboxes(ctx, "o1")
	if len(list) != 1 || list[0].ID != "s2" {
		t.Fatalf("deleted sandbox listed: %+v", list)
	}
	all, _ = st.ListSandboxes(ctx, "")
	if len(all) != 2 || all[0].ID != "s2" || all[1].ID != "s3" {
		t.Fatalf("all after delete: %+v", all)
	}
}

func testUsage(t *testing.T, st store.Store) {
	defer st.Close()
	ctx := context.Background()
	at1 := us(time.Now().Add(-time.Minute))
	at2 := us(time.Now())
	must(t, st.AppendUsage(ctx, store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "create", At: at1, Quantity: 0}))
	must(t, st.AppendUsage(ctx, store.UsageEvent{SandboxID: "s2", OwnerID: "o2", Kind: "exec", Quantity: 5, At: at2}))
	must(t, st.AppendUsage(ctx, store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "destroy", Quantity: 2}))

	// After an error nobody knows whether it was stored.
	at3 := time.Now().UTC().Add(time.Second)
	must(t, st.AppendUsageAgain(ctx, store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "pause", At: at3}))
	must(t, st.AppendUsageAgain(ctx, store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "pause", At: at3}))
	must(t, st.AppendUsageAgain(ctx, store.UsageEvent{SandboxID: "s2", OwnerID: "o2", Kind: "exec", Quantity: 5, At: at2}))

	all, err := st.ListUsage(ctx, "")
	must(t, err)
	if len(all) != 4 || all[3].Kind != "pause" || all[3].Quantity != 1 {
		t.Fatalf("list usage: %+v", all)
	}
	if all[0].ID <= 0 || all[1].ID <= all[0].ID || all[2].ID <= all[1].ID {
		t.Fatalf("usage ids not increasing: %+v", all)
	}
	if all[0].SandboxID != "s1" || all[0].Kind != "create" || all[0].Quantity != 1 || !all[0].At.Equal(at1) {
		t.Fatalf("usage[0]: %+v", all[0])
	}
	if all[1].Quantity != 5 || !all[1].At.Equal(at2) || all[1].OwnerID != "o2" {
		t.Fatalf("usage[1]: %+v", all[1])
	}
	if all[2].At.IsZero() {
		t.Fatal("default At not filled")
	}

	s1, err := st.ListUsage(ctx, "s1")
	must(t, err)
	if len(s1) != 3 || s1[0].Kind != "create" || s1[1].Kind != "destroy" {
		t.Fatalf("usage s1: %+v", s1)
	}
	none, err := st.ListUsage(ctx, "s3")
	must(t, err)
	if len(none) != 0 {
		t.Fatalf("usage s3: %+v", none)
	}
}

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"
)

// stateImporter is implemented by stores that can load a decoded state.json
// snapshot directly (preserving ids and timestamps).
type stateImporter interface {
	importState(ctx context.Context, d memData) error
}

// ImportStateFile imports a legacy JSON state file (the file-backed memory
// store) into st, then renames the file to <path>.imported so the import
// happens once. It is a no-op when path does not exist or when st is a SQL
// store that already holds data; join tokens alone (`sp token create` before
// the first start) don't count as data.
func ImportStateFile(ctx context.Context, st Store, path string) error {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if s, ok := st.(*SQL); ok {
		used, err := s.hasState(ctx, s.db)
		if err != nil {
			return fmt.Errorf("store: import %s: %w", path, err)
		}
		if used {
			return nil
		}
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var d memData
	if err := json.Unmarshal(b, &d); err != nil {
		return fmt.Errorf("store: import %s: %w", path, err)
	}
	normalizeMemData(&d)
	imp, ok := st.(stateImporter)
	if !ok {
		return fmt.Errorf("store: %T cannot import a state file", st)
	}
	err = imp.importState(ctx, d)
	if errors.Is(err, errHasState) {
		return nil // another process imported it first
	}
	if err != nil {
		return fmt.Errorf("store: import %s: %w", path, err)
	}
	return os.Rename(path, path+".imported")
}

// errHasState refuses an import into a store that already holds data.
var errHasState = errors.New("store already holds data")

// hasState reports whether the store holds anything an import would write,
// apart from join tokens.
func (s *SQL) hasState(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
		SELECT 1 FROM api_keys UNION ALL SELECT 1 FROM nodes UNION ALL SELECT 1 FROM templates
		UNION ALL SELECT 1 FROM sandboxes UNION ALL SELECT 1 FROM usage_events UNION ALL SELECT 1 FROM secrets
		UNION ALL SELECT 1 FROM webhooks UNION ALL SELECT 1 FROM snapshots UNION ALL SELECT 1 FROM volumes UNION ALL SELECT 1 FROM owners LIMIT 1) t`).Scan(&n)
	return n > 0, err
}

func normalizeMemData(d *memData) {
	if d.APIKeys == nil {
		d.APIKeys = map[string]APIKey{}
	}
	if d.Nodes == nil {
		d.Nodes = map[string]Node{}
	}
	if d.Templates == nil {
		d.Templates = map[string]Template{}
	}
	if d.Sandboxes == nil {
		d.Sandboxes = map[string]Sandbox{}
	}
	if d.JoinTokens == nil {
		d.JoinTokens = map[string]JoinToken{}
	}
	if d.Version < memVersion {
		alignBuiltInTemplate(d.Templates)
		d.Version = memVersion
	}
}

// alignBuiltInTemplate does what alignTemplateSQL does in a database.
func alignBuiltInTemplate(templates map[string]Template) {
	t, ok := templates["base"]
	if !ok || t != (Template{ID: "base", Name: "base", VCPUs: 2, MemoryMiB: 1024, CreatedAt: t.CreatedAt}) {
		return
	}
	t.VCPUs, t.MemoryMiB = 1, 512
	templates["base"] = t
}

func maxUsageID(events []UsageEvent) int64 {
	var max int64
	for _, e := range events {
		if e.ID > max {
			max = e.ID
		}
	}
	return max
}

func (m *Memory) importState(ctx context.Context, d memData) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	normalizeMemData(&d)
	for id, k := range d.APIKeys {
		if k.CreatedAt.IsZero() {
			k.CreatedAt = time.Now().UTC()
		}
		d.APIKeys[id] = k
	}
	for _, n := range d.Nodes {
		if n.CreatedAt.IsZero() {
			n.CreatedAt = time.Now().UTC()
			d.Nodes[n.ID] = n
		}
	}
	m.data = d
	m.nextUsage = maxUsageID(d.Usage)
	return nil
}

// importSandboxCols are in the order of the arguments in importState.
const importSandboxCols = "id, owner_id, template_id, node_id, runtime, state, snapshot_key, parent_id, metadata, expires_at, preview_auth, created_at, updated_at, deleted_at, api_key_id, egress_policy, idle_pause_sec, idle_delete_sec, state_reason, agent_auth, desktop_link_gen, vcpus, memory_mib, disk_mib, stored_bytes, from_snapshot, suspended, told_state, told_at, name, secret_state, run, end_reason, ingress, volumes, services"

// importState writes a decoded JSON state into the SQL store in one
// transaction, keeping ids, timestamps and soft-deleted rows.
func (s *SQL) importState(ctx context.Context, d memData) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if used, err := s.hasState(ctx, tx); err != nil {
		return err
	} else if used {
		return errHasState
	}
	exec := func(q string, args ...any) error {
		_, err := tx.ExecContext(ctx, s.rebind(q), args...)
		return err
	}
	for _, k := range d.APIKeys {
		if k.CreatedAt.IsZero() {
			k.CreatedAt = time.Now().UTC()
		}
		if err := exec("INSERT INTO api_keys (id, owner_id, name, hash, prefix, created_at, revoked_at, policy, sandbox_id, parent_id, last_used_at, last_client) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			k.ID, k.OwnerID, k.Name, k.Hash, k.Prefix, s.timeArg(k.CreatedAt), s.timePtr(k.RevokedAt), k.Policy, k.SandboxID, k.ParentID, s.timePtr(k.LastUsedAt), k.LastClient); err != nil {
			return err
		}
	}
	for _, o := range d.Owners {
		args, err := s.ownerArgs(o)
		if err != nil {
			return err
		}
		if err := exec(insertOwner, args...); err != nil {
			return err
		}
	}
	for _, t := range d.AdminTokens {
		// Made on this store before the first start, one may be there already.
		if err := exec(insertAdminToken+" ON CONFLICT DO NOTHING", s.adminTokenArgs(t)...); err != nil {
			return err
		}
	}
	for _, sec := range d.Secrets {
		if err := exec(insertSecret, s.secretArgs(sec)...); err != nil {
			return err
		}
	}
	// What was on its way to them stays behind.
	for _, w := range d.Webhooks {
		if err := exec(insertWebhook, s.webhookArgs(w)...); err != nil {
			return err
		}
	}
	for _, h := range d.HostServices {
		args, err := s.hostServiceArgs(h)
		if err != nil {
			return err
		}
		if err := exec(upsertHostService, args...); err != nil {
			return err
		}
	}
	if d.HostServicesRev > 0 { // the nodes have a table with that number
		if err := exec("INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value", hostServicesRev, strconv.FormatInt(d.HostServicesRev, 10)); err != nil {
			return err
		}
	}
	for _, p := range d.AuthProfiles {
		if err := exec(insertAuthProfile, s.authProfileArgs(p)...); err != nil {
			return err
		}
	}
	for _, sn := range d.Snapshots {
		if err := exec(insertSnapshot, s.snapshotArgs(sn)...); err != nil {
			return err
		}
	}
	for _, v := range d.Volumes {
		if err := exec(insertVolume, s.volumeArgs(v)...); err != nil {
			return err
		}
	}
	for _, ar := range d.AccessRequests {
		args, err := s.accessRequestArgs(ar)
		if err != nil {
			return err
		}
		if err := exec(insertAccessRequest, args...); err != nil {
			return err
		}
	}
	for _, n := range d.Nodes {
		if n.CreatedAt.IsZero() {
			n.CreatedAt = time.Now().UTC()
		}
		if n.LastHeartbeat.IsZero() {
			n.LastHeartbeat = n.CreatedAt
		}
		if err := exec(`INSERT INTO nodes
			(id, url, runtime, capacity, token_hash, token_enc, state, sandboxes, version, cpu_template, snapshots_shared, last_heartbeat, created_at,
			 pending_token_hash, pending_token_enc, pending_token_issued_at, token_issued_at, token_rotate, cordoned, features)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			n.ID, n.URL, n.Runtime, n.Capacity, n.TokenHash, nullStr(n.TokenEnc), n.State, n.Sandboxes, n.Version,
			n.CPUTemplate, s.boolArg(n.SnapshotsShared), s.timeArg(n.LastHeartbeat), s.timeArg(n.CreatedAt),
			n.PendingTokenHash, nullStr(n.PendingTokenEnc), s.timeArgOrNil(n.PendingTokenIssuedAt),
			s.timeArgOrNil(n.TokenIssuedAt), s.boolArg(n.TokenRotate), s.boolArg(n.Cordoned), n.Features); err != nil {
			return err
		}
	}
	for _, t := range d.JoinTokens {
		if t.CreatedAt.IsZero() {
			t.CreatedAt = time.Now().UTC()
		}
		// The auto-generated token of a gateway sharing this database may exist.
		if err := exec(`INSERT INTO join_tokens
			(id, token_hash, created_at, expires_at, max_uses, uses, revoked_at)
			VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			t.ID, t.TokenHash, s.timeArg(t.CreatedAt), s.timePtr(t.ExpiresAt), t.MaxUses, t.Uses, s.timePtr(t.RevokedAt)); err != nil {
			return err
		}
	}
	for _, t := range d.Templates {
		if t.CreatedAt.IsZero() {
			t.CreatedAt = time.Now().UTC()
		}
		if err := exec(`INSERT INTO templates
			(id, name, rootfs_key, kernel_key, snapshot_key, vcpus, memory_mib, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			t.ID, t.Name, t.RootfsKey, t.KernelKey, nullStr(t.SnapshotKey), t.VCPUs, t.MemoryMiB, s.timeArg(t.CreatedAt)); err != nil {
			return err
		}
	}
	for _, sb := range d.Sandboxes {
		now := time.Now().UTC()
		if sb.CreatedAt.IsZero() {
			sb.CreatedAt = now
		}
		if sb.UpdatedAt.IsZero() {
			sb.UpdatedAt = sb.CreatedAt
		}
		meta, err := encodeMeta(sb.Metadata)
		if err != nil {
			return err
		}
		q := s.insertSandbox(importSandboxCols)
		if err := exec(q,
			sb.ID, sb.OwnerID, sb.TemplateID, nullStr(sb.NodeID), sb.Runtime, sb.State,
			nullStr(sb.SnapshotKey), nullStr(sb.ParentID), meta, s.timePtr(sb.ExpiresAt), sb.PreviewAuth,
			s.timeArg(sb.CreatedAt), s.timeArg(sb.UpdatedAt), s.timePtr(sb.DeletedAt),
			sb.APIKeyID, sb.EgressPolicy, sb.IdlePauseSec, sb.IdleDeleteSec, sb.StateReason, sb.AgentAuth, sb.DesktopLinkGen,
			sb.VCPUs, sb.MemoryMiB, sb.DiskMiB, sb.StoredBytes, sb.FromSnapshot, sb.Suspended, sb.ToldState, sb.ToldAt, sb.Name, sb.SecretState, sb.Run, sb.EndReason, sb.Ingress, sb.Volumes, sb.Services); err != nil {
			return err
		}
	}
	for _, w := range d.Queue {
		args, err := s.queuedArgs(w)
		if err != nil {
			return err
		}
		if err := exec(insertQueued, args...); err != nil {
			return err
		}
	}
	for _, e := range d.Usage {
		if e.At.IsZero() {
			e.At = time.Now().UTC()
		}
		if e.Quantity == 0 {
			e.Quantity = 1
		}
		q := "INSERT INTO usage_events (sandbox_id, owner_id, kind, quantity, at) VALUES (?, ?, ?, ?, ?)"
		var err error
		if e.ID > 0 {
			q = "INSERT INTO usage_events (id, sandbox_id, owner_id, kind, quantity, at) VALUES (?, ?, ?, ?, ?, ?)"
			_, err = tx.ExecContext(ctx, s.rebind(q), e.ID, e.SandboxID, e.OwnerID, e.Kind, e.Quantity, s.timeArg(e.At))
		} else {
			_, err = tx.ExecContext(ctx, s.rebind(q), e.SandboxID, e.OwnerID, e.Kind, e.Quantity, s.timeArg(e.At))
		}
		if err != nil {
			return err
		}
	}
	if err := s.writeUsageTx(ctx, tx, d.UsageHours); err != nil {
		return err
	}
	if d.UsageKeptFrom > 0 {
		if _, err := tx.ExecContext(ctx, s.rebind("INSERT INTO settings (key, value) VALUES (?, ?)"), usageKeptFrom, strconv.FormatInt(d.UsageKeptFrom, 10)); err != nil {
			return err
		}
	}
	for key, name := range d.AgentDefaults {
		agent, owner, _ := strings.Cut(key, "/")
		if err := exec("INSERT INTO agent_defaults (owner_id, agent, name) VALUES (?, ?, ?)", owner, agent, name); err != nil {
			return err
		}
	}
	for id, uses := range d.SecretUses {
		for _, u := range uses {
			if err := exec(insertSecretUse, id, u.Name, u.Version, s.useTime(u), u.Error); err != nil {
				return err
			}
		}
	}
	if err := s.writeEvents(ctx, tx, d.Events); err != nil {
		return err
	}
	if err := exec("UPDATE event_stream SET last = ?, pruned = ?", d.EventLast, d.EventsPruned); err != nil {
		return err
	}
	if s.pg {
		if _, err := tx.ExecContext(ctx,
			"SELECT setval(pg_get_serial_sequence('usage_events', 'id'), COALESCE((SELECT MAX(id) FROM usage_events), 1), (SELECT COUNT(*) > 0 FROM usage_events))"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

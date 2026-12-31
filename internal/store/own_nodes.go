package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"strings"
	"time"
)

// A node may belong to an owner, who has the machine and can do anything with
// it: read what runs there, and send whatever it likes in the name of the node.
// So nothing of somebody else may get there. The gateway picks the node, and the
// store makes sure once more, where a sandbox or a snapshot gets its node: that
// is before the node hears of it. In a database it is triggers that do so, also
// for a server of an older version beside this one, which knows nothing of such
// nodes.

// LimitNodes is the name of OwnerLimits.MaxNodes.
const LimitNodes = "max_nodes"

// ErrNodeOfAnother is for a sandbox or a snapshot on the node of somebody else.
// It takes a bug to get it.
var ErrNodeOfAnother = errors.New(nodeOfAnother)

const nodeOfAnother = "store: the node is of another owner"

// OwnJoinTokenPrefix begins a join token for nodes of an owner.
const OwnJoinTokenPrefix = "spjo_"

// HashJoinToken is JoinToken.TokenHash of a token. A server of an older version
// looks for another one when the token is of an owner: it would take the node
// for one that is there for everybody.
func HashJoinToken(token string) string {
	if strings.HasPrefix(token, OwnJoinTokenPrefix) {
		return "own:" + HashKey(token)
	}
	return HashKey(token)
}

// CheckNodes returns a *LimitError when an owner who has so many nodes may have
// no other. Revoked ones don't count.
func (l OwnerLimits) CheckNodes(owned int) error {
	most, ok := Limited(l.MaxNodes)
	if !ok || owned < most {
		return nil
	}
	return &LimitError{Name: LimitNodes, Max: int64(most), Used: int64(owned)}
}

// ---- memory ----

// mayUseNode is what the triggers check. The caller holds m.mu.
func (m *Memory) mayUseNode(nodeID, ownerID string) error {
	if o := m.data.Nodes[nodeID].OwnerID; o != "" && o != ownerID {
		return ErrNodeOfAnother
	}
	return nil
}

// ownSandboxes is OwnSandboxes. The caller holds m.mu.
func (m *Memory) ownSandboxes(id string) (n int) {
	for _, s := range m.data.Sandboxes {
		if s.OwnerID == id && s.DeletedAt == nil && s.State != "lost" && m.data.Nodes[s.NodeID].OwnerID != "" {
			n++
		}
	}
	return n
}

func (m *Memory) OwnSandboxes(ctx context.Context, id string) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.ownSandboxes(id), nil
}

func (m *Memory) JoinOwnNode(ctx context.Context, hash string, now time.Time, n Node) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	tokens := maps.Clone(m.data.JoinTokens)
	if err := m.joinOwnNode(hash, now, n); err != nil {
		m.data.JoinTokens = tokens
		return err
	}
	return m.persist()
}

func (m *Memory) joinOwnNode(hash string, now time.Time, n Node) error {
	t, err := m.consumeJoinToken(hash, now)
	if err != nil {
		return err
	}
	if t.OwnerID != n.OwnerID {
		return ErrJoinTokenInvalid
	}
	owned := 0
	for _, o := range m.data.Nodes {
		if o.OwnerID == n.OwnerID && o.ID != n.ID && o.State != "revoked" {
			owned++
		}
	}
	if o := m.owner(n.OwnerID); o != nil {
		if err := o.Limits.CheckNodes(owned); err != nil {
			return err
		}
	}
	return m.putNode(n)
}

// ---- SQL ----

// ownQuery counts the live sandboxes of an owner on its own nodes.
const ownQuery = "SELECT COUNT(*) FROM sandboxes s JOIN nodes n ON n.id = s.node_id WHERE s.owner_id = ? AND s.deleted_at IS NULL AND s.state <> 'lost' AND n.owner_id <> ''"

func (s *SQL) OwnSandboxes(ctx context.Context, id string) (n int, err error) {
	err = s.queryRow(ctx, ownQuery, id).Scan(&n)
	return n, err
}

// onOwnNodes counts for MaxOwnSandboxes, and reports whether nodeID is a node of
// an owner.
func (s *SQL) onOwnNodes(ctx context.Context, tx *sql.Tx, owner, nodeID string) (n int, on bool, err error) {
	var it any
	err = tx.QueryRowContext(ctx, s.rebind("SELECT ("+ownQuery+"), EXISTS (SELECT 1 FROM nodes WHERE id = ? AND owner_id <> '')"), owner, nodeID).Scan(&n, &it)
	return n, scanBool(it), err
}

func (s *SQL) JoinOwnNode(ctx context.Context, hash string, now time.Time, n Node) error {
	return s.ownerTx(ctx, n.OwnerID, func(tx *sql.Tx) error {
		if err := s.txLock(ctx, tx, ownerLock(n.OwnerID)); err != nil {
			return err
		}
		t, err := s.consumeJoinToken(ctx, tx, hash, now)
		if err != nil {
			return err
		}
		if t.OwnerID != n.OwnerID {
			return ErrJoinTokenInvalid
		}
		var owned int
		if err := tx.QueryRowContext(ctx, s.rebind("SELECT COUNT(*) FROM nodes WHERE owner_id = ? AND id <> ? AND state <> 'revoked'"), n.OwnerID, n.ID).Scan(&owned); err != nil {
			return err
		}
		o, err := s.decided(ctx, tx, n.OwnerID)
		if err != nil {
			return err
		}
		if o != nil {
			if err := o.Limits.CheckNodes(owned); err != nil {
				return err
			}
		}
		wrote, err := s.upsertNode(ctx, tx, n, nil)
		if err == nil && !wrote {
			err = ErrConflict
		}
		return err
	})
}

// ownNodesSchema is migration 37.
func ownNodesSchema(pg bool) string {
	add, no := "ADD COLUMN", "INTEGER NOT NULL DEFAULT 0"
	if pg {
		add, no = "ADD COLUMN IF NOT EXISTS", "BOOLEAN NOT NULL DEFAULT false"
	}
	return `
ALTER TABLE nodes ` + add + ` owner_id TEXT NOT NULL DEFAULT '';
ALTER TABLE join_tokens ` + add + ` owner_id TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_hours ` + add + ` own_node ` + no + `;
ALTER TABLE disk_spans ` + add + ` own_node ` + no
}

// ownNodeTriggers go with ownNodesSchema: those of diskTriggers, which now say
// whose node it is, and those that keep a sandbox or a snapshot off the nodes of
// somebody else.
func ownNodeTriggers(pg bool) []string {
	const another = "EXISTS (SELECT 1 FROM nodes n WHERE n.id = NEW.node_id AND n.owner_id <> '' AND n.owner_id <> NEW.owner_id)"
	var out []string
	if !pg {
		out = []string{"DROP TRIGGER IF EXISTS disk_spans_insert", "DROP TRIGGER IF EXISTS disk_spans_update", "DROP TRIGGER IF EXISTS disk_spans_delete"}
		for _, table := range []string{"sandboxes", "snapshots"} {
			refuse := " BEGIN SELECT RAISE(ABORT, '" + nodeOfAnother + "'); END"
			out = append(out,
				"CREATE TRIGGER IF NOT EXISTS own_node_insert_"+table+" BEFORE INSERT ON "+table+" WHEN "+another+refuse,
				"CREATE TRIGGER IF NOT EXISTS own_node_update_"+table+" BEFORE UPDATE OF node_id, owner_id ON "+table+
					" WHEN (OLD.node_id IS NOT NEW.node_id OR OLD.owner_id <> NEW.owner_id) AND "+another+refuse)
		}
		return append(out, diskTriggers(pg, true)...)
	}
	out = []string{`CREATE OR REPLACE FUNCTION safepit_own_node() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF ` + another + ` THEN
		RAISE EXCEPTION '` + nodeOfAnother + `';
	END IF;
	RETURN NEW;
END $$`}
	for _, table := range []string{"sandboxes", "snapshots"} {
		out = append(out,
			"DROP TRIGGER IF EXISTS own_node_insert ON "+table,
			"DROP TRIGGER IF EXISTS own_node_update ON "+table,
			"CREATE TRIGGER own_node_insert BEFORE INSERT ON "+table+" FOR EACH ROW EXECUTE FUNCTION safepit_own_node()",
			"CREATE TRIGGER own_node_update BEFORE UPDATE ON "+table+" FOR EACH ROW WHEN (OLD.node_id IS DISTINCT FROM NEW.node_id OR OLD.owner_id <> NEW.owner_id) EXECUTE FUNCTION safepit_own_node()")
	}
	return append(out, diskTriggers(pg, true)...)
}

// ownLimitsSchema is migration 49.
func ownLimitsSchema(pg bool) string {
	add := "ADD COLUMN"
	if pg {
		add = "ADD COLUMN IF NOT EXISTS"
	}
	return "ALTER TABLE sandbox_queue " + add + " placement TEXT NOT NULL DEFAULT '';" +
		"ALTER TABLE nodes " + add + " built TEXT NOT NULL DEFAULT '';" +
		"ALTER TABLE nodes " + add + " sleep TEXT NOT NULL DEFAULT '';" + trafficSchema
}

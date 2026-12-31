package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"github.com/Danutu89/safepit/internal/proto"
)

// Labels of nodes, and which of them an owner may use (docs/CONFIGURATION.md,
// "Pools of nodes"). A node says its labels when it joins, and that counts only
// while nobody has said any: from then on they are up to SetNodeLabels.

// keepLabels is what becomes of the labels of a node when its row is written.
func keepLabels(old, said proto.NodeLabels) proto.NodeLabels {
	if old != nil {
		return old
	}
	return said
}

func (m *Memory) SetNodeLabels(ctx context.Context, id string, l proto.NodeLabels) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.data.Nodes[id]
	if !ok {
		return ErrNotFound
	}
	if n.OwnerID != "" {
		return ErrNodeOfAnother
	}
	n.Labels = proto.NodeLabels{}
	maps.Copy(n.Labels, l)
	m.data.Nodes[id] = n
	return m.persist()
}

func (s *SQL) SetNodeLabels(ctx context.Context, id string, l proto.NodeLabels) error {
	if l == nil {
		l = proto.NodeLabels{} // taken away, not never said
	}
	text, err := labelsText(l)
	if err != nil {
		return err
	}
	err = affected(s.exec(ctx, "UPDATE nodes SET labels = ? WHERE id = ? AND owner_id = ''", text, id))
	if errors.Is(err, ErrNotFound) {
		if _, err := s.GetNode(ctx, id); err != nil {
			return err
		}
		return ErrNodeOfAnother
	}
	return err
}

// labelsText is l in a column: "" for nil, "{}" for none.
func labelsText(l proto.NodeLabels) (string, error) {
	if l == nil {
		return "", nil
	}
	b, err := json.Marshal(l)
	return string(b), err
}

func scanLabels(text string) (l proto.NodeLabels, err error) {
	if text == "" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(text), &l); err != nil {
		return nil, fmt.Errorf("store: labels: %w", err)
	}
	return l, nil
}

// nodeLabelsSchema is migration 46.
func nodeLabelsSchema(pg bool) string {
	add := addColumn(pg)
	return "ALTER TABLE nodes " + add + "labels TEXT NOT NULL DEFAULT ''; " +
		"ALTER TABLE sandbox_moves " + add + "avoid TEXT NOT NULL DEFAULT ''"
}

// ownerPoolsSchema is migration 47.
func ownerPoolsSchema(pg bool) string {
	return "ALTER TABLE owners " + addColumn(pg) + "pools TEXT NOT NULL DEFAULT ''"
}

func addColumn(pg bool) string {
	if pg {
		return "ADD COLUMN IF NOT EXISTS "
	}
	return "ADD COLUMN "
}

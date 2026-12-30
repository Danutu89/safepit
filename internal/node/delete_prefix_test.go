package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// bulkStore is a store that deletes many keys at once, as S3 does.
type bulkStore struct {
	snapshot.SnapshotStore
	bulk  [][]string
	one   int
	stuck string // a key that stays
}

func (s *bulkStore) Delete(ctx context.Context, key string) error {
	s.one++
	return s.SnapshotStore.Delete(ctx, key)
}

func (s *bulkStore) DeleteAll(ctx context.Context, keys []string) map[string]error {
	s.bulk = append(s.bulk, keys)
	failed := map[string]error{}
	for _, k := range keys {
		if k == s.stuck {
			failed[k] = errors.New("refused")
		} else if err := s.SnapshotStore.Delete(ctx, k); err != nil {
			failed[k] = err
		}
	}
	return failed
}

// The objects of a sandbox go to a bucket as one deletion, not one by one, and
// one that stays is an error.
func TestDeletePrefixIsOneDeletion(t *testing.T) {
	n, _ := newHookNode(t, Config{})
	store := &bulkStore{SnapshotStore: n.cfg.Snapshots}
	n.cfg.Snapshots = store
	var want []string
	for i := range 50 {
		want = append(want, fmt.Sprintf("sandboxes/a/packs/%02d", i))
	}
	for _, k := range append(want, "sandboxes/ab/packs/00") {
		if _, err := store.Put(t.Context(), k, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	store.stuck = want[3]
	if err := n.DeleteSnapshotPrefix(t.Context(), "sandboxes/a/"); err == nil || err.Error() != "refused" {
		t.Errorf("an object is still there, and the error is %v", err)
	}
	store.stuck = ""
	if err := n.DeleteSnapshotPrefix(t.Context(), "sandboxes/a/"); err != nil {
		t.Error(err)
	}
	if store.one != 0 || len(store.bulk) != 2 || !slices.Equal(store.bulk[0], want) || !slices.Equal(store.bulk[1], want[3:4]) {
		t.Errorf("%d single deletes, and together %v", store.one, store.bulk)
	}
	if left, err := store.List(t.Context(), ""); err != nil || len(left) != 1 {
		t.Errorf("left: %v, %v", left, err)
	}
}

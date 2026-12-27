package node

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// sweepStore is a disk store that also sweeps, as S3 does.
type sweepStore struct {
	*snapshot.Disk
	swept []string
}

func (s *sweepStore) Sweep(ctx context.Context, prefix string) error {
	s.swept = append(s.swept, prefix)
	return nil
}

// Deleting a snapshot also removes the blocks only its lists named.
func TestDeleteSnapshotPrefixSweeps(t *testing.T) {
	d, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := &sweepStore{Disk: d}
	ctx := context.Background()
	if _, err := st.Put(ctx, "sandboxes/sb/fork/rootfs.blocks", strings.NewReader("{}")); err != nil {
		t.Fatal(err)
	}
	n := &Node{cfg: Config{Snapshots: st}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := n.DeleteSnapshotPrefix(ctx, "sandboxes/sb/fork/"); err != nil {
		t.Fatal(err)
	}
	if len(st.swept) != 1 || st.swept[0] != "sandboxes/sb/fork/" {
		t.Fatalf("swept %v", st.swept)
	}
}

// A hibernated snapshot with block lists exists only while its lists do.
func TestSnapshotKeysHaveTheBlockLists(t *testing.T) {
	m := &snapshot.Manifest{
		Format: snapshot.FormatBlocks,
		Parts:  map[string]string{"vmstate": "sandboxes/sb/hibernate/vmstate"},
		Blocks: map[string]string{"mem": "sandboxes/sb/hibernate/mem.blocks", "rootfs": "sandboxes/sb/hibernate/rootfs.blocks"},
	}
	got := strings.Join(snapshotKeys("sb", m), ",")
	want := "sandboxes/sb/hibernate/manifest.json,sandboxes/sb/hibernate/mem.blocks,sandboxes/sb/hibernate/rootfs.blocks,sandboxes/sb/hibernate/vmstate"
	if got != want {
		t.Fatalf("keys\n got %s\nwant %s", got, want)
	}
}

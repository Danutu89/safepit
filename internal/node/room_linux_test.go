package node

import (
	"errors"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// As resize_test.go, which needs the df of Linux.
func TestResizeNeedsRoom(t *testing.T) {
	n, rt := newResizeNode(t, 100, Config{Resources: gibForAll})
	onMachine(rt.bindRuntime, 4<<10, 2)
	mustSized(t, n, "sb2", 1<<10, 1)
	var tooBig *sizeError
	if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 3<<10 + 1}); !errors.As(err, &tooBig) {
		t.Errorf("more than the node gives out in all: %v", err)
	}
	if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 2<<10 + 1, Restart: true}); !nodeFull(err) {
		t.Errorf("more than is left: %v", err)
	}
	if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 2 << 10, Restart: true}); err != nil {
		t.Fatalf("all that is left: %v", err)
	}
	if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone {
		t.Fatalf("%+v", r)
	}
	if err := createSized(n, "sb3", 1, 1); !nodeFull(err) {
		t.Errorf("what it grew by is taken: %v", err)
	}
	// Less always goes, on a node that gave out more than it has too.
	onMachine(rt.bindRuntime, 2<<10, 2)
	if _, err := n.Resize(t.Context(), "sb1", proto.ResizeRequest{MemoryMiB: 1 << 10, Restart: true}); err != nil {
		t.Errorf("smaller: %v", err)
	}
	awaitRebuild(t, n, "sb1")
}

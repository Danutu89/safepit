package gateway

import (
	"errors"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

func TestPick(t *testing.T) {
	now := time.Now()
	nodes := []store.Node{
		{ID: "a", State: "ready", Runtime: "firecracker", Capacity: 2, LastHeartbeat: now},
		{ID: "b", State: "ready", Runtime: "gvisor", Capacity: 10, LastHeartbeat: now},
		{ID: "c", State: "draining", Runtime: "firecracker", LastHeartbeat: now},
		{ID: "d", State: "ready", Runtime: "firecracker", LastHeartbeat: now.Add(-time.Hour)},
	}
	active := map[string]int{"a": 1, "b": 3}
	n, err := Pick(nodes, "", active, nil, "", now)
	if err != nil || n.ID != "a" {
		t.Fatalf("want a (least loaded), got %v %v", n.ID, err)
	}
	active["a"] = 2 // full
	if n, _ := Pick(nodes, "", active, nil, "", now); n.ID != "b" {
		t.Fatalf("want b when a is full, got %s", n.ID)
	}
	if _, err := Pick(nodes, "", active, nil, "firecracker", now); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("want ErrNoCapacity, got %v", err)
	}
	if _, err := Pick(nodes, "", map[string]int{}, func(string) bool { return false }, "", now); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("disconnected nodes must not be picked, got %v", err)
	}
}

func TestPickFork(t *testing.T) {
	now := time.Now()
	nodes := []store.Node{
		{ID: "src", State: "ready", Runtime: "firecracker", CPUTemplate: "T2", Capacity: 1, LastHeartbeat: now},
		{ID: "same", State: "ready", Runtime: "firecracker", CPUTemplate: "T2", Capacity: 2, LastHeartbeat: now},
		{ID: "tpl", State: "ready", Runtime: "firecracker", CPUTemplate: "T3S", Capacity: 10, LastHeartbeat: now},
		{ID: "rt", State: "ready", Runtime: "gvisor", CPUTemplate: "T2", Capacity: 10, LastHeartbeat: now},
		{ID: "full", State: "ready", Runtime: "firecracker", CPUTemplate: "T2", Capacity: 1, LastHeartbeat: now},
		{ID: "stale", State: "ready", Runtime: "firecracker", CPUTemplate: "T2", Capacity: 10, LastHeartbeat: now.Add(-time.Hour)},
		{ID: "drain", State: "draining", Runtime: "firecracker", CPUTemplate: "T2", Capacity: 10, LastHeartbeat: now},
	}
	active := map[string]int{"src": 1, "same": 0, "full": 1}
	n, err := PickFork(nodes, "", active, nil, "firecracker", "T2", "src", now)
	if err != nil || n.ID != "same" {
		t.Fatalf("want same, got %q %v", n.ID, err)
	}
	// Connected filter.
	if _, err := PickFork(nodes, "", active, func(id string) bool { return id != "same" }, "firecracker", "T2", "src", now); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("want ErrNoCapacity with only disconnected candidates, got %v", err)
	}
	// No node with a matching cpu_template.
	nodes = append(nodes, store.Node{ID: "t2b", State: "ready", Runtime: "firecracker", CPUTemplate: "T2", Capacity: 2, LastHeartbeat: now})
	if n, err := PickFork(nodes, "", active, nil, "firecracker", "T2", "src", now); err != nil || n.ID != "same" {
		t.Fatalf("want same over t2b, got %q %v", n.ID, err)
	}
	if _, err := PickFork(nodes, "", active, nil, "gvisor", "T2", "src", now); err != nil {
		t.Fatalf("gvisor with template T2: %v", err)
	}
	if _, err := PickFork(nodes, "", active, nil, "firecracker", "T9", "src", now); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("want ErrNoCapacity for unknown template, got %v", err)
	}
}

func TestPreviewHost(t *testing.T) {
	s := &Server{cfg: Config{Domain: "example.com"}}
	port, id, ok := s.parsePreviewHost("3000-sbabc123.safepit.example.com:8080")
	if !ok || port != 3000 || id != "sbabc123" {
		t.Fatalf("got %d %q %v", port, id, ok)
	}
	for _, h := range []string{"example.com", "safepit.example.com", "x-sb1.safepit.example.com", "3000-.safepit.example.com", "3000-sb1.safepit.evil.com",
		"+3000-sb1.safepit.example.com", "03000-sb1.safepit.example.com"} {
		if _, _, ok := s.parsePreviewHost(h); ok {
			t.Errorf("%q should not be a preview host", h)
		}
	}
}

// A node of an owner is only for that owner, and never for one who has none.
func TestPickTheSide(t *testing.T) {
	now := time.Now()
	var nodes []store.Node
	for id, owner := range map[string]string{"ours": "", "a1": "a", "b1": "b"} {
		nodes = append(nodes, store.Node{ID: id, OwnerID: owner, State: "ready", Runtime: "local", LastHeartbeat: now})
	}
	for on, want := range map[side]string{"": "ours", "a": "a1", "b": "b1", "c": ""} {
		n, err := Pick(nodes, on, nil, nil, "", now)
		if n.ID != want || (err != nil) != (want == "") {
			t.Errorf("Pick for %q: %q %v, want %q", on, n.ID, err, want)
		}
		if n, err = PickFork(nodes, on, nil, nil, "local", "", "elsewhere", now); n.ID != want || (err != nil) != (want == "") {
			t.Errorf("PickFork for %q: %q %v, want %q", on, n.ID, err, want)
		}
	}
}

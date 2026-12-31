package gateway

import (
	"errors"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// loadOf is so many sandboxes on each node: "a", 1, "b", 2.
func loadOf(l ...any) map[string]store.NodeLoad {
	out := map[string]store.NodeLoad{}
	for i := 0; i < len(l); i += 2 {
		out[l[i].(string)] = store.NodeLoad{Sandboxes: l[i+1].(int)}
	}
	return out
}

func copyFor(on side, runtime, cpuTemplate, src string) placing {
	return placing{on: on, copyOf: &store.Node{ID: src, Runtime: runtime, CPUTemplate: cpuTemplate}, not: map[string]bool{src: true}}
}

func TestPick(t *testing.T) {
	now := time.Now()
	nodes := []store.Node{
		{ID: "a", State: "ready", Runtime: "firecracker", Capacity: 2, LastHeartbeat: now},
		{ID: "b", State: "ready", Runtime: "gvisor", Capacity: 10, LastHeartbeat: now},
		{ID: "c", State: "draining", Runtime: "firecracker", LastHeartbeat: now},
		{ID: "d", State: "ready", Runtime: "firecracker", LastHeartbeat: now.Add(-time.Hour)},
	}
	active := loadOf("a", 1, "b", 3)
	n, err := Pick(nodes, placing{}, active, nil, now)
	if err != nil || n.ID != "a" {
		t.Fatalf("want a (least loaded), got %v %v", n.ID, err)
	}
	active = loadOf("a", 2, "b", 3) // a is full
	if n, _ := Pick(nodes, placing{}, active, nil, now); n.ID != "b" {
		t.Fatalf("want b when a is full, got %s", n.ID)
	}
	if _, err := Pick(nodes, placing{runtime: "firecracker"}, active, nil, now); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("want ErrNoCapacity, got %v", err)
	}
	if _, err := Pick(nodes, placing{}, nil, func(string) bool { return false }, now); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("disconnected nodes must not be picked, got %v", err)
	}
}

func TestPickForACopy(t *testing.T) {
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
	active := loadOf("src", 1, "same", 0, "full", 1)
	n, err := Pick(nodes, copyFor("", "firecracker", "T2", "src"), active, nil, now)
	if err != nil || n.ID != "same" {
		t.Fatalf("want same, got %q %v", n.ID, err)
	}
	// Connected filter.
	if _, err := Pick(nodes, copyFor("", "firecracker", "T2", "src"), active, func(id string) bool { return id != "same" }, now); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("want ErrNoCapacity with only disconnected candidates, got %v", err)
	}
	// No node with a matching cpu_template.
	nodes = append(nodes, store.Node{ID: "t2b", State: "ready", Runtime: "firecracker", CPUTemplate: "T2", Capacity: 2, LastHeartbeat: now})
	if n, err := Pick(nodes, copyFor("", "firecracker", "T2", "src"), active, nil, now); err != nil || n.ID != "same" {
		t.Fatalf("want same over t2b, got %q %v", n.ID, err)
	}
	if _, err := Pick(nodes, copyFor("", "gvisor", "T2", "src"), active, nil, now); err != nil {
		t.Fatalf("gvisor with template T2: %v", err)
	}
	if _, err := Pick(nodes, copyFor("", "firecracker", "T9", "src"), active, nil, now); !errors.Is(err, ErrNoCapacity) {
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
		n, err := Pick(nodes, placing{on: on}, nil, nil, now)
		if n.ID != want || (err != nil) != (want == "") {
			t.Errorf("Pick for %q: %q %v, want %q", on, n.ID, err, want)
		}
		if n, err = Pick(nodes, copyFor(on, "local", "", "elsewhere"), nil, nil, now); n.ID != want || (err != nil) != (want == "") {
			t.Errorf("Pick for a copy for %q: %q %v, want %q", on, n.ID, err, want)
		}
	}
}

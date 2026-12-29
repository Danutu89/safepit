package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestGatewaySeedsDefaultTemplateOnlyIfMissing(t *testing.T) {
	ctx := context.Background()
	created := time.Now().UTC().Truncate(time.Microsecond)

	// Missing: base is created at gateway start.
	st := store.NewMemory()
	s, err := New(Config{Store: st, ReaperInterval: -1, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetTemplate(ctx, "base"); err != nil || got.VCPUs != 1 || got.MemoryMiB != 512 {
		t.Fatalf("seeded base template: %+v %v", got, err)
	}
	s.Close()

	// Existing: never overwritten.
	st2 := store.NewMemory()
	custom := store.Template{ID: "base", Name: "Base custom", RootfsKey: "r", KernelKey: "k", VCPUs: 8, MemoryMiB: 8192, CreatedAt: created}
	if err := st2.UpsertTemplate(ctx, custom); err != nil {
		t.Fatal(err)
	}
	s2, err := New(Config{Store: st2, ReaperInterval: -1, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := st2.GetTemplate(ctx, "base")
	if err != nil || got.Name != custom.Name || got.VCPUs != 8 || got.MemoryMiB != 8192 || !got.CreatedAt.Equal(created) {
		t.Fatalf("existing template overwritten: %+v %v", got, err)
	}
}

// A create that says no size gets its template's, and one that does keeps it.
func TestCreateUsesTheSizeOfItsTemplate(t *testing.T) {
	st := store.NewMemory()
	if err := st.UpsertTemplate(t.Context(), store.Template{ID: "mine", Name: "mine", VCPUs: 4}); err != nil {
		t.Fatal(err)
	}
	s, n := policyServer(t, st, nil)
	for _, c := range []struct {
		body       string
		vcpus, mem int
	}{
		{`{}`, 1, 512},
		{`{"template":"coding-agent"}`, 2, 2048},
		{`{"template":"coding-agent","memory_mib":4096}`, 2, 4096},
		{`{"template":"coding-agent","vcpus":1,"memory_mib":1024}`, 1, 1024},
		{`{"template":"mine"}`, 4, 512}, // what it doesn't say is the default
	} {
		if rec := s.call(t.Context(), "a", http.MethodPost, "/v1/sandboxes", c.body); rec.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
		n.mu.Lock()
		got := n.last
		n.mu.Unlock()
		if got.VCPUs != c.vcpus || got.MemoryMiB != c.mem {
			t.Errorf("%s: node got %d vCPU, %d MiB; want %d, %d", c.body, got.VCPUs, got.MemoryMiB, c.vcpus, c.mem)
		}
	}
}

// As the default template, coding-agent keeps its own size.
func TestCodingAgentAsTheDefaultTemplate(t *testing.T) {
	st := store.NewMemory()
	s, n := policyServer(t, st, func(c *Config) { c.DefaultTemplate = "coding-agent" })
	if rec := s.call(t.Context(), "a", http.MethodPost, "/v1/sandboxes", `{}`); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if n.last.Template != "coding-agent" || n.last.VCPUs != 2 || n.last.MemoryMiB != 2048 {
		t.Fatalf("node got %+v", n.last)
	}
}

func TestCreateWithDisk(t *testing.T) {
	s, n := policyServer(t, store.NewMemory(), nil)
	for _, disk := range []int{0, minDiskMiB, 20480, maxDiskMiB} {
		s.make("a", fmt.Sprintf(`{"disk_mib":%d}`, disk))
		if want := cmp.Or(disk, proto.DefaultDiskMiB); n.last.DiskMiB != want {
			t.Errorf("node got a disk of %d MiB, want %d", n.last.DiskMiB, want)
		}
	}
	for _, disk := range []int{-1, minDiskMiB - 1, maxDiskMiB + 1} {
		if body := s.want(http.StatusBadRequest, "a", "POST", "/v1/sandboxes", fmt.Sprintf(`{"disk_mib":%d}`, disk)); !strings.Contains(body, "disk_mib") {
			t.Errorf("%d: %s", disk, body)
		}
	}
}

// A fork that has no place next to its source has the size of it elsewhere too.
func TestForkOnAnotherNodeKeepsTheSize(t *testing.T) {
	st := store.NewMemory()
	s := newTestServer(t, st, nil)
	restored := make(chan proto.NodeRestoreRequest, 1)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/snapshot"):
			writeJSON(w, http.StatusOK, proto.NodeSnapshotResponse{ManifestPrefix: "p/", VCPUs: 3, MemoryMiB: 700, DiskMiB: 9000})
			return
		case strings.HasSuffix(r.URL.Path, "/restore"):
			var req proto.NodeRestoreRequest
			json.NewDecoder(r.Body).Decode(&req)
			restored <- req
		}
		writeJSON(w, http.StatusOK, proto.NodeSandbox{State: proto.StateRunning, Runtime: "local"})
	}))
	defer node.Close()
	add := func(id string, capacity int) {
		if err := st.UpsertNode(t.Context(), store.Node{ID: id, Runtime: "local", State: "ready", Capacity: capacity, SnapshotsShared: true, LastHeartbeat: time.Now()}); err != nil {
			t.Fatal(err)
		}
		s.nodes.put(newNodeConn(id, "tok", node.URL))
	}
	add("n1", 1)
	id := s.make("a", `{}`)
	add("n2", 1)
	s.want(http.StatusCreated, "a", "POST", "/v1/sandboxes/"+id+"/fork", `{}`)
	select {
	case got := <-restored:
		if got.VCPUs != 3 || got.MemoryMiB != 700 || got.DiskMiB != 9000 {
			t.Errorf("restored with %d vCPU, %d MiB, disk %d MiB", got.VCPUs, got.MemoryMiB, got.DiskMiB)
		}
	default:
		t.Error("the fork was not restored on the other node")
	}
}

// Images and builds need more room than the default disk.
func TestDockerTemplate(t *testing.T) {
	s, n := policyServer(t, store.NewMemory(), nil)
	s.want(http.StatusCreated, "a", http.MethodPost, "/v1/sandboxes", `{"template":"docker"}`)
	n.mu.Lock()
	got := n.last
	n.mu.Unlock()
	if got.VCPUs != 2 || got.MemoryMiB != 4096 || got.DiskMiB != 20480 {
		t.Errorf("node got %d vCPU, %d MiB, disk %d", got.VCPUs, got.MemoryMiB, got.DiskMiB)
	}
}

// Whoever opens the preview of a desktop controls it, so it is never public.
func TestDesktopTemplate(t *testing.T) {
	s, n := policyServer(t, store.NewMemory(), nil)
	for _, c := range []struct {
		body             string
		vcpus, mem, disk int
	}{
		{`{"template":"desktop"}`, 4, 8192, 20480},
		{`{"template":"desktop","preview_auth":"token","vcpus":2,"memory_mib":4096,"disk_mib":40960}`, 2, 4096, 40960},
	} {
		var sb proto.Sandbox
		if err := json.Unmarshal([]byte(s.want(http.StatusCreated, "a", http.MethodPost, "/v1/sandboxes", c.body)), &sb); err != nil {
			t.Fatal(err)
		}
		if sb.PreviewAuth != "token" {
			t.Errorf("%s: preview_auth %q, want token", c.body, sb.PreviewAuth)
		}
		n.mu.Lock()
		got := n.last
		n.mu.Unlock()
		if got.VCPUs != c.vcpus || got.MemoryMiB != c.mem || got.DiskMiB != c.disk {
			t.Errorf("%s: node got %d vCPU, %d MiB, disk %d", c.body, got.VCPUs, got.MemoryMiB, got.DiskMiB)
		}
	}
	body := s.want(http.StatusBadRequest, "a", http.MethodPost, "/v1/sandboxes", `{"template":"desktop","preview_auth":"public"}`)
	if !strings.Contains(body, "desktop") {
		t.Errorf("the refusal doesn't say why: %s", body)
	}
}

// The screen of t3os is a desktop too: whoever opens its preview controls it.
func TestT3OSTemplate(t *testing.T) {
	st := store.NewMemory()
	s, n := policyServer(t, st, nil)
	seeded, err := st.GetTemplate(t.Context(), "t3os")
	if err != nil || seeded.ID != "t3os" || seeded.Name != "t3os" || seeded.VCPUs != 4 || seeded.MemoryMiB != 8192 {
		t.Fatalf("seeded t3os template: %+v %v", seeded, err)
	}
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(s.want(http.StatusCreated, "a", http.MethodPost, "/v1/sandboxes", `{"template":"t3os"}`)), &sb); err != nil {
		t.Fatal(err)
	}
	if sb.PreviewAuth != "token" {
		t.Errorf("preview_auth %q, want token", sb.PreviewAuth)
	}
	n.mu.Lock()
	got := n.last
	n.mu.Unlock()
	if got.VCPUs != 4 || got.MemoryMiB != 8192 || got.DiskMiB != 20480 {
		t.Errorf("node got %d vCPU, %d MiB, disk %d", got.VCPUs, got.MemoryMiB, got.DiskMiB)
	}
	s.want(http.StatusBadRequest, "a", http.MethodPost, "/v1/sandboxes", `{"template":"t3os","preview_auth":"public"}`)
}

func TestNaviTemplate(t *testing.T) {
	st := store.NewMemory()
	s, n := policyServer(t, st, nil)
	seeded, err := st.GetTemplate(t.Context(), "navi")
	if err != nil || seeded.ID != "navi" || seeded.Name != "navi" || seeded.VCPUs != 4 || seeded.MemoryMiB != 8192 {
		t.Fatalf("seeded navi template: %+v %v", seeded, err)
	}
	for _, c := range []struct {
		body             string
		vcpus, mem, disk int
	}{
		{`{"template":"navi"}`, 4, 8192, 40960},
		{`{"template":"navi","vcpus":6,"memory_mib":12288,"disk_mib":65536}`, 6, 12288, 65536},
	} {
		s.want(http.StatusCreated, "a", http.MethodPost, "/v1/sandboxes", c.body)
		n.mu.Lock()
		got := n.last
		n.mu.Unlock()
		if got.VCPUs != c.vcpus || got.MemoryMiB != c.mem || got.DiskMiB != c.disk {
			t.Errorf("%s: node got %d vCPU, %d MiB, disk %d", c.body, got.VCPUs, got.MemoryMiB, got.DiskMiB)
		}
	}
}

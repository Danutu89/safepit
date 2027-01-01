package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// sizeNode is a node that gives its sandboxes the size that they ask for, unless
// they only get it with a restart.
type sizeNode struct {
	got      []string // the bodies of the PATCHes
	now      proto.Size
	next     *proto.Size
	revert   *proto.SizeRevert
	restarts int // how many more answers say that it restarts
	failed   bool
	needs    bool // a restart
}

func (n *sizeNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := proto.NodeSandbox{ID: "sb1", State: proto.StateRunning}
	if r.Method == http.MethodPatch {
		b, _ := io.ReadAll(r.Body)
		n.got = append(n.got, strings.TrimSpace(string(b)))
		var req proto.ResizeRequest
		_ = json.Unmarshal(b, &req)
		to := n.now
		if req.VCPUs != 0 {
			to.VCPUs = req.VCPUs
		}
		if req.MemoryMiB != 0 {
			to.MemoryMiB = req.MemoryMiB
		}
		if req.RevertAfterSec != 0 {
			n.revert = &proto.SizeRevert{VCPUs: n.now.VCPUs, MemoryMiB: n.now.MemoryMiB, At: time.Now().Add(time.Duration(req.RevertAfterSec) * time.Second).UTC()}
		}
		if n.needs && !req.Restart {
			n.next = &to
		} else {
			n.now, n.next = to, nil
		}
	}
	if n.restarts > 0 {
		n.restarts--
		s.Rebuild = &proto.Rebuild{Kind: proto.RebuildResize, State: proto.RebuildRunning, Step: "starting on the same disk"}
	} else if n.failed {
		s.Rebuild = &proto.Rebuild{Kind: proto.RebuildResize, State: proto.RebuildFailed, Step: "starting on the same disk", Error: "no room"}
	}
	size := n.now
	s.Size, s.NextSize, s.SizeRevert = &size, n.next, n.revert
	writeJSON(w, http.StatusOK, s)
}

func newSizeServer(t *testing.T) (*testServer, *sizeNode) {
	t.Helper()
	s, n := newTestServer(t, store.NewMemory(), nil), &sizeNode{now: proto.Size{VCPUs: 2, MemoryMiB: 4096, DiskMiB: 8192}}
	s.addNode(n)
	s.features(proto.NodeFeatures...)
	s.addSandbox("sb1", "a")
	return s, n
}

func TestResizeForAWhile(t *testing.T) {
	s, n := newSizeServer(t)
	sb := decode[proto.Sandbox](t, s.want(200, "a", "PATCH", "/v1/sandboxes/sb1", `{"vcpus":8,"memory_mib":16384,"revert_after_sec":900}`))
	if sb.Size == nil || sb.Size.VCPUs != 8 || sb.SizeRevert == nil || sb.SizeRevert.VCPUs != 2 || sb.SizeRevert.MemoryMiB != 4096 {
		t.Fatalf("%+v, gets back %+v", sb.Size, sb.SizeRevert)
	}
	if sb = decode[proto.Sandbox](t, s.want(200, "a", "GET", "/v1/sandboxes/sb1", "")); sb.SizeRevert == nil {
		t.Fatal("a GET doesn't say that it gets smaller again")
	}
	s.want(200, "a", "PATCH", "/v1/sandboxes/sb1", `{"revert_after_sec":60}`)
	if want := []string{`{"vcpus":8,"memory_mib":16384,"revert_after_sec":900}`, `{"revert_after_sec":60}`}; !slices.Equal(n.got, want) {
		t.Fatalf("the node got %q, want %q", n.got, want)
	}
	n.got = nil
	for body, says := range map[string]string{
		`{"vcpus":8,"revert_after_sec":59}`:                "from 60 to 86400",
		`{"vcpus":8,"revert_after_sec":0}`:                 "from 60 to 86400",
		`{"vcpus":8,"revert_after_sec":86401}`:             "from 60 to 86400",
		`{"vcpus":8,"revert_after_sec":9223372036854775}`:  "from 60 to 86400",
		`{"vcpus":8,"revert_after_sec":60,"restart":true}`: "needs no restart",
		`{"name":"x","revert_after_sec":60}`:               "in one request",
	} {
		if got := s.want(400, "a", "PATCH", "/v1/sandboxes/sb1", body); !strings.Contains(got, says) {
			t.Errorf("%s: %s, want %q", body, got, says)
		}
	}
	// An older node would leave it that large, and nobody would know.
	s.features(slices.DeleteFunc(slices.Clone(proto.NodeFeatures), func(f string) bool { return f == proto.NodeFeatureRevert })...)
	s.refused(409, proto.CodeNodeTooOld, "a", "PATCH", "/v1/sandboxes/sb1", `{"vcpus":8,"revert_after_sec":60}`)
	if n.got != nil {
		t.Fatalf("the node was asked: %q", n.got)
	}
}

// The gateway learns of a size that a node changed by itself, and tells others.
func TestANodeTellsOfASize(t *testing.T) {
	s := toldServer(t, store.NewMemory())
	if err := s.cfg.Store.CreateSandbox(t.Context(), store.Sandbox{ID: "sb1", OwnerID: "a", TemplateID: "base", NodeID: "n1", Runtime: "local", State: proto.StateRunning,
		VCPUs: 2, MemoryMiB: 4096, DiskMiB: 8192}); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	tell := func(id, why string, size *proto.Size) proto.NodeEvent {
		return proto.NodeEvent{ID: id, SandboxID: "sb1", Type: proto.EventSandboxResized, Reason: why, At: at, Size: size}
	}
	own := proto.Size{VCPUs: 2, MemoryMiB: 4096, DiskMiB: 9000}
	s.nodeTells(204, tell("evt_1", proto.ResizedRequest, &proto.Size{VCPUs: 8, MemoryMiB: 16384, DiskMiB: 9000}), tell("evt_2", proto.ResizedRevert, &own),
		tell("evt_3", proto.ResizedRevert, nil), tell("evt_4", proto.ResizedRevert, &proto.Size{VCPUs: -1, MemoryMiB: 1, DiskMiB: 1}),
		proto.NodeEvent{ID: "evt_5", SandboxID: "sb1", Type: proto.EventSandboxPaused, Reason: "idle", At: at, Size: &proto.Size{VCPUs: 1, MemoryMiB: 1, DiskMiB: 1}})
	sb, err := s.cfg.Store.GetSandbox(t.Context(), "sb1")
	if err != nil || sb.VCPUs != 2 || sb.MemoryMiB != 4096 || sb.DiskMiB != 9000 {
		t.Fatalf("%+v, %v", sb, err)
	}
	page, err := s.cfg.Store.ListEvents(t.Context(), store.EventQuery{After: -1, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ev := range page.Events {
		d := decode[proto.EventData](t, ev.Data)
		text := ev.ID + " " + d.Reason
		if d.Size != nil {
			text += " " + toolJSON(d.Size)
		}
		got = append(got, text)
	}
	if want := []string{`evt_1 request {"vcpus":8,"memory_mib":16384,"disk_mib":9000}`, `evt_2 revert {"vcpus":2,"memory_mib":4096,"disk_mib":9000}`, "evt_5 idle"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestMCPResize(t *testing.T) {
	s, n := newSizeServer(t)
	call := func(args string, fails bool) mcpSize {
		t.Helper()
		text, failed := s.tool("a", "/mcp", "resize_sandbox", args)
		if failed != fails {
			t.Fatalf("%s: failed is %v: %s", args, failed, text)
		}
		return decode[mcpSize](t, text)
	}
	a := call(`{"sandbox_id":"sb1","memory_mib":16384,"revert_after_sec":900}`, false)
	if a.Size == nil || a.Size.MemoryMiB != 16384 || a.SizeRevert == nil || a.SizeRevert.MemoryMiB != 4096 || !strings.Contains(a.Note, "size_revert") {
		t.Fatalf("%+v", a)
	}
	// What it can only have after a restart.
	n.needs, n.revert = true, nil
	if a = call(`{"sandbox_id":"sb1","vcpus":4}`, false); a.NextSize == nil || a.NextSize.VCPUs != 4 || !strings.Contains(a.Note, "restart=true") {
		t.Fatalf("%+v", a)
	}
	n.restarts = 2
	if a = call(`{"sandbox_id":"sb1","vcpus":4,"restart":true}`, false); a.Size == nil || a.Size.VCPUs != 4 || a.NextSize != nil || a.Note != "" || n.restarts != 0 {
		t.Fatalf("%+v, and %d answers are left", a, n.restarts)
	}
	n.restarts, n.failed = 1, true
	if a = call(`{"sandbox_id":"sb1","restart":true}`, true); !strings.Contains(a.Note, "no room") {
		t.Fatalf("%+v", a)
	}
	n.got = nil
	for args, says := range map[string]string{
		`{"vcpus":4}`:                                         "sandbox_id is required",
		`{"sandbox_id":"sb1"}`:                                "nothing to change",
		`{"sandbox_id":"sb1","memory":4096}`:                  "did you mean memory_mib?",
		`{"sandbox_id":"sb1","vcpus":0}`:                      "vcpus must be from 1 to 32",
		`{"sandbox_id":"sb1","vcpus":4,"revert_after_sec":5}`: "from 60 to 86400",
		`{"sandbox_id":"sb2","vcpus":4}`:                      "not found",
	} {
		if text, failed := s.tool("a", "/mcp", "resize_sandbox", args); !failed || !strings.Contains(text, says) {
			t.Errorf("%s: %s, want %q", args, text, says)
		}
	}
	if text, failed := s.tool("b", "/mcp", "resize_sandbox", `{"sandbox_id":"sb1","vcpus":4}`); !failed || !strings.Contains(text, "not found") {
		t.Errorf("another owner: %s", text)
	}
	if n.got != nil {
		t.Errorf("the node was asked: %q", n.got)
	}
}

// What an owner may have at most holds for an agent too.
func TestMCPSizesWithinTheLimits(t *testing.T) {
	s, _ := ownerServer(t, store.NewMemory(), false, nil)
	s.setOwner("a", `{"limits":{"max_vcpus_per_sandbox":4,"max_memory_mib_per_sandbox":8192}}`)
	id := s.sandboxOf("a", "create_sandbox", `{"vcpus":2,"memory_mib":4096,"disk_mib":9000}`).SandboxID
	if sb, err := s.cfg.Store.GetSandbox(t.Context(), id); err != nil || sb.VCPUs != 2 || sb.MemoryMiB != 4096 || sb.DiskMiB != 9000 {
		t.Fatalf("%+v, %v", sb, err)
	}
	for _, tc := range []struct{ name, args, says string }{
		{"resize_sandbox", `{"sandbox_id":"` + id + `","vcpus":8,"revert_after_sec":900}`, "more than the 4"},
		{"create_sandbox", `{"memory_mib":16384}`, "8192"},
		{"create_sandbox", `{"vcpus":0}`, "vcpus must be"},
	} {
		if text, failed := s.tool("a", "/mcp", tc.name, tc.args); !failed || !strings.Contains(text, tc.says) {
			t.Errorf("%s %s: %s, want %q", tc.name, tc.args, text, tc.says)
		}
	}
	if list, err := s.cfg.Store.ListSandboxes(t.Context(), "a"); err != nil || len(list) != 1 {
		t.Errorf("%d sandboxes, %v", len(list), err)
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// fakeServer answers as a server on Firecracker, for the scenarios that only
// mean something there: it says which sandboxes booted and which came out of a
// ready VM.
type fakeServer struct {
	mu       sync.Mutex
	next     int
	live     map[string]int // id -> memory
	served   int64
	limit    int
	boots    func(n int) bool // whether the nth sandbox booted
	refuse   func(n int) bool // whether the nth create fails
	mostLive int
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	id := strings.TrimPrefix(r.URL.Path, "/v1/sandboxes/")
	switch {
	case r.URL.Path == "/stats":
		answer(counters{SandboxRSS: 1 << 20})
	case r.URL.Path == "/ready-vms":
		answer(runtime.ReadyStats{Limit: f.limit, VMs: f.limit, Served: f.served, Sizes: []runtime.ReadySize{
			{MemoryMiB: 512, VMs: warmBurst, MemoryBytes: warmBurst << 20}, {MemoryMiB: 8192, VMs: warmBurst, MemoryBytes: warmBurst << 21}}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
		var req proto.CreateSandboxRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.next++
		if f.refuse != nil && f.refuse(f.next) {
			http.Error(w, `{"error":"no capacity"}`, http.StatusServiceUnavailable)
			return
		}
		id := fmt.Sprintf("sb%d", f.next)
		f.live[id] = req.MemoryMiB
		f.mostLive = max(f.mostLive, len(f.live))
		if len(f.live) <= warmBurst && f.limit > 0 {
			f.served++
		}
		answer(proto.Sandbox{ID: id, State: proto.StateRunning})
	case r.Method == http.MethodDelete && f.live[id] > 0:
		delete(f.live, id)
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(id, "/exec") && f.live[strings.TrimSuffix(id, "/exec")] > 0:
		var n int
		_, _ = fmt.Sscanf(id, "sb%d/", &n)
		res := proto.ExecResult{Stdout: "console=ttyS0 safepit.template=1\n"}
		if f.boots != nil && f.boots(n) {
			res.Stdout = "console=ttyS0\n"
		}
		answer(res)
	default:
		http.NotFound(w, r)
	}
}

// fakeBench is a round of the group g against f.
func fakeBench(t *testing.T, f *fakeServer) *bench {
	t.Helper()
	f.live = map[string]int{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	at := ready{URL: srv.URL, Key: "k", Debug: srv.URL}
	b := &bench{opts: &options{runtime: "firecracker", only: regexp.MustCompile(""), memory: 256, batch: 2, budget: time.Millisecond},
		rep: &report{}, prefix: "g/", srv: &server{ready: at, procs: []*serverProc{{ready: at}}}, hc: srv.Client()}
	var err error
	if b.c, err = b.client("k"); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *bench) find(t *testing.T, name string) *result {
	t.Helper()
	i := slices.IndexFunc(b.rep.Results, func(r *result) bool { return r.Name == name })
	if i < 0 {
		t.Fatalf("no %s", name)
	}
	return b.rep.Results[i]
}

func TestReadyCreates(t *testing.T) {
	f := &fakeServer{limit: 2 * warmBurst}
	b := fakeBench(t, f)
	if err := readyCreates(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	// One after another they all find a ready VM, and of 20 at once only 10 do.
	for name, want := range map[string]float64{"g/create-512M/from-ready": 100, "g/create-8G-c10/from-ready": 100, "g/create-8G-c20/from-ready": 50} {
		if got := b.find(t, name).Rounds[0]["ready_pct"]; got != want {
			t.Errorf("%s: %v%%, want %v%%", name, got, want)
		}
	}
	if r := b.find(t, "g/create-512M-c10"); r.Ops != 2*warmBurst || r.Errors != 0 {
		t.Errorf("%+v", r)
	}
	if got := b.find(t, "g/one-ready-VM-of-8192M").Rounds[0]["mem_kb"]; got != 2048 {
		t.Errorf("a ready VM of 8 GiB takes %v KiB", got)
	}
	if got := b.find(t, "g/all-ready-VMs"); got.Ops != 2*warmBurst || got.Rounds[0]["mem_kb"] != 1024 {
		t.Errorf("all of them: %+v", got)
	}
	if len(f.live) != 0 || f.mostLive != 2*warmBurst {
		t.Errorf("%d sandboxes left, at most %d at once", len(f.live), f.mostLive)
	}
}

// Without ready VMs the same creates run, and nothing is said about VMs.
func TestReadyCreatesOff(t *testing.T) {
	b := fakeBench(t, &fakeServer{})
	if err := readyCreates(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if len(b.rep.Results) != 6 {
		t.Errorf("%d scenarios, want the 6 creates", len(b.rep.Results))
	}
	for _, r := range b.rep.Results {
		if strings.Contains(r.Name, "ready") {
			t.Errorf("there is a %s", r.Name)
		}
	}
}

// A create that boots, after the template's snapshot is there, is an error of
// warm: its time would be of something else.
func TestWarmCreatesThatBoot(t *testing.T) {
	f := &fakeServer{boots: func(n int) bool { return n == 3 }, refuse: func(n int) bool { return n == 4 }}
	b := fakeBench(t, f)
	if err := warmCreates(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	r := b.find(t, "g/create")
	if r.Ops != warmBurst-1 || r.Errors != 2 || !strings.Contains(r.FirstErr, "no capacity") {
		t.Errorf("%+v", r)
	}
	if r := b.find(t, "g/create-c10"); r.Ops != 2*warmBurst || r.Errors != 0 {
		t.Errorf("%+v", r)
	}
	if len(f.live) != 0 {
		t.Errorf("sandboxes left: %v", f.live)
	}
}

// Waiting for the template's snapshot or for ready VMs ends with the run.
func TestAwaitEndsWithTheRun(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &fakeServer{}
	f.boots = func(int) bool { return true }
	b := fakeBench(t, f)
	time.AfterFunc(50*time.Millisecond, cancel)
	if err := b.awaitTemplate(ctx, 512); !errors.Is(err, context.Canceled) {
		t.Errorf("the template: %v", err)
	}
	if len(f.live) != 0 {
		t.Errorf("sandboxes left: %v", f.live)
	}
	if err := b.awaitReady(ctx, 1024, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("ready VMs of a size that nobody makes: %v", err)
	}
}

// A server that makes no sandboxes ends the groups with its error, and is in the
// report as one.
func TestScenariosWithoutSandboxes(t *testing.T) {
	for name, run := range map[string]func(context.Context, *bench) error{
		"life": lifecycle, "warm": warmCreates, "ready": readyCreates, "exec": execs, "files": files, "hibernate": hibernation,
		"fork": forks, "preview": previews, "control": control,
	} {
		b := fakeBench(t, &fakeServer{refuse: func(int) bool { return true }})
		if err := run(t.Context(), b); err == nil {
			t.Errorf("%s: no error", name)
		}
		if name == "life" {
			if r := b.find(t, "g/create"); r.Errors != 2 || r.Ops != 0 || !strings.Contains(r.FirstErr, "no capacity") {
				t.Errorf("life/create: %+v", r)
			}
		}
	}
	// Egress makes its sandboxes from a policy.
	b := fakeBench(t, &fakeServer{refuse: func(int) bool { return true }})
	if err := egress(t.Context(), b); err == nil || !strings.Contains(err.Error(), "no capacity") {
		t.Errorf("egress: %v", err)
	}
}

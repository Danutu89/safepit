package runtime

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// liveVMM stands in front of the API of the fake VMMs: it has the vCPUs and the
// virtio-mem device of a real one, whose guest does what the test says.
type liveVMM struct {
	mu        sync.Mutex
	vm        fcMachineConfig
	mem       fcHotplugMemory
	plugged   int
	requested int
	most      int   // what the guest plugs at most, -1 for all
	least     int   // what it can't give back
	online    int   // CPUs of the guest
	stuck     bool  // the guest changes no CPU
	oldAgent  bool  // it has no /v1/system/cpus
	limits    []int // memory.max in MiB at each PATCH of the memory
	cpuMax    []string
	cgroup    string
}

func (v *liveVMM) agent(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/system/cpus" {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.oldAgent {
		http.NotFound(w, r)
		return
	}
	v.cpuMax = append(v.cpuMax, v.file("cpu.max"))
	var req proto.CPUsRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	if !v.stuck {
		v.online = req.VCPUs
	}
	_ = json.NewEncoder(w).Encode(proto.CPUsStatus{Online: v.online, Present: v.vm.VCPUCount})
}

func (v *liveVMM) file(name string) string {
	b, _ := os.ReadFile(filepath.Join(v.cgroup, name))
	return strings.TrimSpace(string(b))
}

func (v *liveVMM) limitMiB() int {
	var n int64
	fmt.Sscan(v.file("memory.max"), &n)
	return int(n >> 20)
}

// serve answers the calls that are about it, and passes on the others.
func (v *liveVMM) serve(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/machine-config" && r.URL.Path != "/hotplug/memory" {
			next.ServeHTTP(w, r)
			return
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == "GET" && r.URL.Path == "/machine-config":
			_ = json.NewEncoder(w).Encode(v.vm)
			return
		case r.URL.Path == "/machine-config":
			_ = json.Unmarshal(b, &v.vm)
		case r.Method == "PUT":
			_ = json.Unmarshal(b, &v.mem)
		case v.mem.TotalSizeMiB == 0:
			http.Error(w, `{"fault_message":"no such device"}`, http.StatusBadRequest)
			return
		case r.Method == "GET":
			_ = json.NewEncoder(w).Encode(fcHotplugStatus{TotalSizeMiB: v.mem.TotalSizeMiB, PluggedSizeMiB: v.plugged, RequestedSizeMiB: v.requested})
			return
		case r.Method == "PATCH":
			var u fcHotplugUpdate
			_ = json.Unmarshal(b, &u)
			v.limits = append(v.limits, v.limitMiB())
			v.requested, v.plugged = u.RequestedSizeMiB, max(u.RequestedSizeMiB, v.least)
			if v.most >= 0 {
				v.plugged = min(v.plugged, v.most)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// liveFake is a jailed runtime with one sandbox, sb1, of 2 vCPUs and 512 MiB, that
// can grow to 6 and 2048 MiB.
func liveFake(t *testing.T, vcpus, memMiB int) (*Firecracker, *liveVMM) {
	t.Helper()
	f, ctl, _ := jailedFake(t)
	v := &liveVMM{most: -1, online: 2, cgroup: filepath.Join(f.CgroupRoot, "firecracker", "sb1")}
	ctl.guest = http.HandlerFunc(v.agent)
	ctl.front = v.serve
	f.FirecrackerVersion = "Firecracker v1.19.0"
	f.openLive(vcpus, memMiB)
	f.live.cpus, f.live.wait = 64, 200*time.Millisecond
	if err := os.MkdirAll(v.cgroup, 0o755); err != nil {
		t.Fatal(err)
	}
	spec := Spec{ID: "sb1", VCPUs: 2, MemoryMiB: 512, DiskMiB: 1}
	for _, l := range jailerCgroupLimits(spec) { // as the jailer does
		if err := os.WriteFile(filepath.Join(v.cgroup, l[0]), []byte(l[1]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	return f, v
}

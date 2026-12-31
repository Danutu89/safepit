package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func cpuFiles(t *testing.T, dir, max, stat string) (has func() string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"cpu.max": max, "cpu.stat": stat} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return func() string {
		b, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

func testCPULimit(t *testing.T, rt CPULimiter, id string, has func() string) {
	t.Helper()
	if used, err := rt.CPUUsed(id); err != nil || used != 2500*time.Millisecond {
		t.Errorf("used %s (%v)", used, err)
	}
	if err := rt.LimitCPU(id, 2); err != nil || has() != "200000 100000\n" {
		t.Errorf("the limit that it has: %q (%v), want it left alone", has(), err)
	}
	if err := rt.LimitCPU(id, 1.5); err != nil || has() != "150000 100000" {
		t.Errorf("1.5 vCPUs: %q (%v)", has(), err)
	}
	if err := rt.LimitCPU("nobody", 1); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	if _, err := rt.CPUUsed("nobody"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}

const (
	twoCPUs = "200000 100000\n"
	cpuStat = "nr_periods 5\nusage_usec 2500000\nuser_usec 1\n"
)

func TestFirecrackerCPULimit(t *testing.T) {
	f, _, _ := jailedFake(t)
	has := cpuFiles(t, filepath.Join(f.CgroupRoot, "firecracker", "sb1"), twoCPUs, cpuStat)
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1, VCPUs: 2}); err != nil {
		t.Fatal(err)
	}
	testCPULimit(t, f, "sb1", has)

	f, _ = fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if err := f.LimitCPU("sb1", 1); !errors.Is(err, ErrNoCPULimit) {
		t.Errorf("without the jailer: %v", err)
	}
}

func TestGVisorCPULimit(t *testing.T) {
	g := &GVisor{hostRoot: t.TempDir(), insts: map[string]*gvInst{"sb1": {}}}
	root := filepath.Join(g.hostRoot, "sys/fs/cgroup")
	has := cpuFiles(t, filepath.Join(root, "sb1"), twoCPUs, cpuStat)
	if err := g.LimitCPU("sb1", 1); !errors.Is(err, ErrNoCPULimit) {
		t.Errorf("with cgroup v1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu"), 0o600); err != nil {
		t.Fatal(err)
	}
	testCPULimit(t, g, "sb1", has)
}

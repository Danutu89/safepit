//go:build linux

package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRealGVisorCutCreateLeavesNothing: a caller that goes away kills runsc
// create at any moment, also after it started the sandbox and before it wrote
// the state file that runsc delete goes by.
func TestRealGVisorCutCreateLeavesNothing(t *testing.T) {
	g := realGVisor(t)
	const rounds, atOnce = 15, 4
	failed := 0
	for i := range rounds {
		ctx, cancel := context.WithCancel(t.Context())
		stop := time.AfterFunc(time.Duration(2*i)*time.Millisecond, cancel)
		errs := make([]error, atOnce)
		var wg sync.WaitGroup
		for j := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				id := fmt.Sprintf("gvcut%d-%d", i, j)
				if _, errs[j] = g.Create(ctx, Spec{ID: id, MemoryMiB: 256}); errs[j] == nil {
					if err := g.Destroy(context.Background(), id); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		wg.Wait()
		stop.Stop()
		cancel()
		for j, err := range errs {
			if err != nil {
				failed++
			}
			id := fmt.Sprintf("gvcut%d-%d", i, j)
			if _, err := os.Stat(filepath.Join("/sys/fs/cgroup", id)); err == nil {
				t.Errorf("cut after %d ms, the cgroup of %s is left", 2*i, id)
			}
		}
	}
	if failed == 0 {
		t.Error("no create was cut")
	}
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range procs {
		if b, _ := os.ReadFile(p); strings.Contains(string(b), g.DataDir+"/") {
			t.Errorf("%s still runs: %s", filepath.Dir(p), strings.ReplaceAll(string(b), "\x00", " "))
		}
	}
	t.Logf("%d of %d creates were cut", failed, rounds*atOnce)
}

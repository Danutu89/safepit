package runtime

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/Danutu89/safepit/internal/metrics"
)

// Every reason for the end of a sandbox has a value of its own in the metrics.
func TestReasonsHaveAMetric(t *testing.T) {
	events := filepath.Join(t.TempDir(), "memory.events")
	for want, s := range map[string]string{"memory_limit": "oom 1\noom_kill 1\n", "node_memory": "oom 0\noom_kill 1\n", "stopped": "oom 0\noom_kill 0\n"} {
		if err := os.WriteFile(events, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := metrics.LostReason(exitReason(events, Spec{})); got != want {
			t.Errorf("%q is counted as %s, want %s", s, got, want)
		}
	}
	// Those that are only words in the code.
	files, _ := filepath.Glob("*.go")
	found := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`in\.lost = "([^"]+)"`).FindAllSubmatch(b, -1) {
			found++
			if metrics.LostReason(string(m[1])) == metrics.Other {
				t.Errorf("%s: %q has no value in metrics.LostReason", f, m[1])
			}
		}
	}
	if found < 2 {
		t.Errorf("found %d reasons, there were 2", found)
	}
}

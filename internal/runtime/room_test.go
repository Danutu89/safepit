package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRoom(t *testing.T) {
	r, err := roomIn(t.TempDir())
	if err != nil || r.DiskBytes <= 0 {
		t.Errorf("%+v, %v", r, err)
	}
	if _, err := roomIn(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("no error for a missing directory")
	}
	for text, want := range map[string]int64{
		"MemTotal:       16000 kB\nMemFree:         1000 kB\nMemAvailable:    2000 kB\n": 2000 << 10,
		"MemTotal:       16000 kB\n":    -1,
		"MemAvailable:    x kB\n":       -1,
		"MemAvailable:    2000 pages\n": -1,
	} {
		p := filepath.Join(t.TempDir(), "meminfo")
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := availableMemory(p); got != want {
			t.Errorf("%q: %d, want %d", text, got, want)
		}
	}
	if got := availableMemory("/nonexistent"); got != -1 {
		t.Errorf("without the file: %d", got)
	}
}

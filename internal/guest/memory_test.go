package guest

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMemory(t *testing.T) {
	_, c := newTestGuest(t)
	if st, err := c.Status(t.Context()); err != nil || st.MemoryMiB != 0 || st.MemoryUsedMiB != 0 {
		t.Fatalf("on somebody's machine: %+v, %v", st, err)
	}
	s := &Server{cfg: Config{System: true}, memInfo: filepath.Join(t.TempDir(), "meminfo")}
	for text, want := range map[string][2]int{
		"MemTotal:        4096000 kB\nMemFree:          102400 kB\nMemAvailable:    3072000 kB\n": {4000, 1000},
		"MemTotal:        4096000 kB\nMemFree:          102400 kB\n":                              {},
		"MemTotal:        1024 kB\nMemAvailable:    3072000 kB\n":                                 {},
		"MemTotal:        x kB\nMemAvailable:    1 kB\n":                                          {},
		"": {},
	} {
		if err := os.WriteFile(s.memInfo, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if total, used := s.memory(); total != want[0] || used != want[1] {
			t.Errorf("%q: %d MiB, %d used; want %v", text, total, used, want)
		}
	}
}

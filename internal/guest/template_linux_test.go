package guest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// What a template's VM does before its snapshot, on a /proc of files.
func TestSettle(t *testing.T) {
	proc := t.TempDir()
	thread := filepath.Join(proc, "77")
	for _, dir := range []string{"sys/vm", "77"} {
		if err := os.MkdirAll(filepath.Join(proc, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"sys/vm/drop_caches", "sys/vm/compact_memory"} {
		if err := os.WriteFile(filepath.Join(proc, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(thread, "comm"), []byte("ext4lazyinit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(proc, "sys/vm", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	var paces []int
	pace := func(n int) error { paces = append(paces, n); return nil }

	// While the kernel still writes to the disk there is nothing to trim, and it
	// writes without waiting between the groups.
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := settle(ctx, proc, pace, func() error { t.Error("trimmed too early"); return nil })
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "still being initialized") {
		t.Errorf("with ext4lazyinit running: %v", err)
	}
	if got := read("compact_memory"); got != "" {
		t.Errorf("compacted too early: %q", got)
	}
	if !slices.Equal(paces, []int{0, defaultItablePace}) {
		t.Errorf("init_itable was set to %v, want 0 and then the default back", paces)
	}

	// A filesystem that does not grow keeps its mount as it is.
	paces = nil
	if err := os.RemoveAll(thread); err != nil {
		t.Fatal(err)
	}
	if err := settle(t.Context(), proc, pace, func() error { return nil }); err != nil || len(paces) != 0 {
		t.Errorf("%v, init_itable set to %v", err, paces)
	}
	// One that can't be remounted is initialized all the same, at the kernel's pace.
	if err := os.MkdirAll(thread, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(thread, "comm"), []byte("ext4lazyinit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = os.RemoveAll(thread)
	}()
	refused := 0
	err = settle(t.Context(), proc, func(int) error { refused++; return errors.New("EPERM") }, func() error { return nil })
	if err != nil || refused != 1 {
		t.Errorf("with a remount refused: %v, %d tries", err, refused)
	}

	for _, f := range []string{"sys/vm/drop_caches", "sys/vm/compact_memory"} {
		if err := os.WriteFile(filepath.Join(proc, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const garbage = 64 << 20
	var before, after runtime.MemStats
	trims := 0
	err = settle(t.Context(), proc, pace, func() error {
		trims++
		if read("drop_caches") != "3" || read("compact_memory") != "" {
			t.Error("the trim is not between the caches and the compaction")
		}
		b := make([]byte, garbage)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		runtime.KeepAlive(b)
		runtime.ReadMemStats(&before)
		return errors.New("a disk that can't")
	})
	if err != nil || trims != 1 || read("compact_memory") != "1" {
		t.Errorf("%v, %d trims, compact_memory %q", err, trims, read("compact_memory"))
	}
	runtime.ReadMemStats(&after)
	if had, has := before.HeapSys-before.HeapReleased, after.HeapSys-after.HeapReleased; has+garbage/2 > had {
		t.Errorf("the heap holds %d KiB after it and %d before: the garbage was not given back", has>>10, had>>10)
	}
}

package guest

import "time"

// Out of memory, a guest without swap may not end a process but hang: the kernel
// drops the code of the running programs, which it can read back from the disk,
// and does so for ever. All CPUs are busy and nobody gets anywhere, but the kernel
// sees progress, so its OOM killer may stay out of it. See WatchMemory.
const (
	// In thrashWindow, some program waited for memory for thrashStall. The kernel
	// tells this at most once per window.
	thrashStall  = time.Second
	thrashWindow = 2 * time.Second
	// That many windows in a row are a hang and not a busy moment.
	thrashWindows = 3
	// With more than a twentieth of the memory available the wait has another
	// reason, and ending a process would not help.
	thrashAvailable = 20
)

type thrash struct {
	windows int
	last    time.Time
}

// stalled notes a window with a stall, and reports whether a process has to go.
func (t *thrash) stalled(now time.Time, available, total uint64) bool {
	if now.Sub(t.last) > 2*thrashWindow {
		t.windows = 0
	}
	t.last = now
	if available > total/thrashAvailable {
		t.windows = 0
		return false
	}
	t.windows++
	if t.windows < thrashWindows {
		return false
	}
	t.windows = 0 // what the end of one frees takes a moment to show
	return true
}

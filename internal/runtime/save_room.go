package runtime

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The sentry writes a sandbox's snapshot itself, so what the disk doesn't have
// yet counts in the sandbox's memory limit, next to the guest's memory. At
// memory.max the kernel doesn't wait for the disk: it kills the sandbox. Over
// memory.high it makes the sentry wait. A guest that left no room for that gets
// a higher memory.max, by saveRoomMiB+saveReserveMiB at most and only for the
// save: it stands still meanwhile, and the limit is back before it goes on.
const (
	saveRoomMiB    = 64 // for the sentry and for what waits for the disk
	saveReserveMiB = 32 // between memory.high and memory.max
	limitSlackMiB  = 2  // under the limit when it comes back
	// saveRooms is how many sandboxes of a node may be over their limit at once.
	saveRooms = 4
)

var (
	// roomWait is how long a guest stands still for its limit to fit again.
	roomWait = 2 * time.Second
	// roomGrace is how long it may then run before the limit is back in any case,
	// also if that kills it: more memory than its size is not for keeping.
	roomGrace = 10 * time.Second
)

type saveRoom struct {
	mu     sync.Mutex // held for a save: they take turns
	place  bool       // it has one of the saveRooms
	raised bool       // memory.max is over the limit
	until  time.Time  // when that ends, if the guest runs with it
}

func (g *GVisor) memoryFile(in *gvInst, name string) string {
	return filepath.Join(filepath.Dir(g.memoryEvents(in.id)), name)
}

func (g *GVisor) setMemory(in *gvInst, name string, v int64) error {
	fh, err := os.OpenFile(g.memoryFile(in, name), os.O_WRONLY, 0) // not one of our making
	if err != nil {
		return err
	}
	s := "max"
	if v > 0 {
		s = strconv.FormatInt(v, 10)
	}
	_, err = fh.WriteString(s + "\n")
	return errors.Join(err, fh.Close())
}

// saveLimits are the limits for a save now. ok is false where there is no
// memory.high to set: cgroup v1, or no cgroup.
func (g *GVisor) saveLimits(in *gvInst) (high, top int64, ok bool) {
	if _, err := os.Stat(g.memoryFile(in, "memory.high")); err != nil {
		return 0, 0, false
	}
	b, err := os.ReadFile(g.memoryFile(in, "memory.stat"))
	if err != nil {
		return 0, 0, false
	}
	var used int64 // what only the sandbox can free: it has no swap
	for line := range strings.Lines(string(b)) {
		switch k, v, _ := strings.Cut(strings.TrimSpace(line), " "); k {
		case "anon", "shmem", "kernel":
			n, _ := strconv.ParseInt(v, 10, 64)
			used += n
		}
	}
	limit := effectiveMemoryLimitBytes(in.spec)
	// Not over the limit by more for a guest that is over it already.
	high = max(limit-saveReserveMiB<<20, min(used, limit)+saveRoomMiB<<20)
	return high, max(limit, high+saveReserveMiB<<20), true
}

// placeForRoom waits for one of the saveRooms if the save will need it, while
// the guest still runs.
func (g *GVisor) placeForRoom(ctx context.Context, in *gvInst) error {
	g.roomOnce.Do(func() { g.room = make(chan struct{}, saveRooms) })
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, top, ok := g.saveLimits(in); !ok || in.saving.place || top <= effectiveMemoryLimitBytes(in.spec) {
		return nil
	}
	select {
	case g.room <- struct{}{}:
		in.saving.place = true
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// beginRoom sets the limits for the save of a guest that stands still, and
// reports whether endRoom has to follow. Without them the save may still succeed.
// Caller holds in.saving.mu.
func (g *GVisor) beginRoom(in *gvInst) bool {
	high, top, ok := g.saveLimits(in)
	if !ok {
		return in.saving.place
	}
	if top > effectiveMemoryLimitBytes(in.spec) {
		_ = g.placeForRoom(context.Background(), in) // it grew since the last look
		if err := g.setMemory(in, "memory.max", top); err != nil {
			slog.Warn("no room for a snapshot in the memory limit of a sandbox", "sandbox", in.id, "err", err)
			return true
		}
		in.saving.raised = true
	}
	_ = g.setMemory(in, "memory.high", high)
	return true
}

// endRoom takes the room back before the guest goes on. The files in dir go to
// the disk first: until then their memory can't be freed, and a guest that takes
// more in the next moment would be killed for it. One that has half its memory
// free doesn't wait for that. Caller holds in.saving.mu.
func (g *GVisor) endRoom(in *gvInst, dir string) {
	r := &in.saving
	if r.raised || g.usedMemory(in) > effectiveMemoryLimitBytes(in.spec)/2 {
		dropFiles(dir)
	}
	if !r.raised {
		g.normalLimits(in)
		return
	}
	for end := time.Now().Add(roomWait); ; time.Sleep(5 * time.Millisecond) {
		if g.fitsLimit(in) || !r.until.IsZero() && !time.Now().Before(r.until) {
			g.normalLimits(in)
			return
		}
		if time.Now().After(end) {
			break
		}
	}
	if r.until.IsZero() { // else one waits already, and a new save gives no more time
		r.until = time.Now().Add(roomGrace)
		go g.awaitLimit(in)
	}
}

// awaitLimit ends the room of a guest that runs with it.
func (g *GVisor) awaitLimit(in *gvInst) {
	r := &in.saving
	for {
		time.Sleep(50 * time.Millisecond)
		r.mu.Lock()
		if r.raised && (g.fitsLimit(in) || !time.Now().Before(r.until)) {
			g.normalLimits(in)
		}
		done := !r.raised
		r.mu.Unlock()
		if done {
			return
		}
	}
}

// fitsLimit has the kernel free what it can and reports whether the limit would
// hold. Under it nothing is killed: over memory.high a guest waits.
func (g *GVisor) fitsLimit(in *gvInst) bool {
	under := effectiveMemoryLimitBytes(in.spec) - limitSlackMiB<<20
	_ = g.setMemory(in, "memory.high", under)
	return g.usedMemory(in) <= under+limitSlackMiB<<19 // 0 if it is gone, with its limits
}

// usedMemory is all that counts in the sandbox's limit.
func (g *GVisor) usedMemory(in *gvInst) int64 {
	b, err := os.ReadFile(g.memoryFile(in, "memory.current"))
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return math.MaxInt64
	}
	return n
}

// normalLimits gives the sandbox the limits of its size. Caller holds
// in.saving.mu.
func (g *GVisor) normalLimits(in *gvInst) {
	r := &in.saving
	if r.raised {
		err := g.setMemory(in, "memory.max", effectiveMemoryLimitBytes(in.spec))
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENODEV) {
			slog.Error("the memory limit of a sandbox is still raised", "sandbox", in.id, "err", err)
		}
	}
	_ = g.setMemory(in, "memory.high", 0)
	if r.place {
		<-g.room
	}
	r.place, r.raised, r.until = false, false, time.Time{}
}

// dropFiles writes the files in dir to the disk and frees their memory. Tests
// replace it.
var dropFiles = func(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if fh, err := os.Open(p); err == nil {
			_ = fh.Sync()
			dropCache(fh)
			fh.Close()
		}
		return nil
	})
}

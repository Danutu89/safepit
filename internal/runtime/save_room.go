package runtime

import (
	"context"
	"errors"
	"fmt"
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
// save: it stands still meanwhile, and doesn't go on before the limit is back. If
// the node has no memory left for that, the kernel ends this sandbox (dieFirst).
const (
	saveRoomMiB    = 64 // for the sentry and for what waits for the disk
	saveReserveMiB = 32 // between memory.high and memory.max
	limitSlackMiB  = 2  // under the limit when it comes back
	// saveRooms is how many sandboxes of a node may be over their limit at once.
	saveRooms = 4
)

// roomWait bounds how long a guest stands still for its memory to fit in its
// limit again, once its files are on the disk. After that the limit is back in
// any case, also if that ends the sandbox: it holds more than its size.
var roomWait = 5 * time.Second

type saveRoom struct {
	mu     sync.Mutex // held for a save: they take turns
	place  bool       // it has one of the saveRooms
	raised bool       // memory.max is over the limit
	paused bool       // by Pause, or for the time of a save
	score  string     // the oom_score_adj it had before it was raised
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

// beginRoom sets the limits for the save of a guest that stands still. Without
// them the save may still succeed: an error is only of ctx. Caller holds
// in.saving.mu.
func (g *GVisor) beginRoom(ctx context.Context, in *gvInst) error {
	high, top, ok := g.saveLimits(in)
	if !ok {
		return nil
	}
	if top > effectiveMemoryLimitBytes(in.spec) {
		if !in.saving.place { // it grew since the last look
			if err := g.placeForRoom(ctx, in); err != nil {
				return err
			}
		}
		err := g.dieFirst(in)
		if err == nil {
			err = g.setMemory(in, "memory.max", top)
		}
		if err != nil {
			slog.WarnContext(ctx, "no room for a snapshot in the memory limit of a sandbox", "sandbox", in.id, "err", err)
			if !in.saving.raised {
				g.normalScore(in)
			}
			return nil
		}
		in.saving.raised = true
	}
	_ = g.setMemory(in, "memory.high", high)
	return nil
}

// lowerLimit takes a raised limit back. The guest must not go on when it fails.
// The files in dir go to the disk first: until then their memory can't be freed.
// Caller holds in.saving.mu.
func (g *GVisor) lowerLimit(in *gvInst, dir string) error {
	if !in.saving.raised {
		return nil
	}
	dropFiles(dir)
	limit := effectiveMemoryLimitBytes(in.spec)
	under := limit - limitSlackMiB<<20
	for end := time.Now().Add(roomWait); ; time.Sleep(5 * time.Millisecond) {
		// Has the kernel free what it can. Over memory.high nothing is killed.
		_ = g.setMemory(in, "memory.high", under)
		late := time.Now().After(end)
		if !late && g.usedMemory(in) > under+limitSlackMiB<<19 {
			continue
		}
		err := g.setMemory(in, "memory.max", limit)
		if err == nil || gone(err) {
			break
		}
		if late {
			return fmt.Errorf("runtime/gvisor: sandbox %s stands still, its memory limit can't be put back: %w", in.id, err)
		}
	}
	in.saving.raised = false
	g.normalScore(in)
	return nil
}

// dieFirst has the kernel end this sandbox, and not a bigger one next to it, when
// what it takes over its limit is the last memory of the node.
func (g *GVisor) dieFirst(in *gvInst) error {
	if in.saving.score != "" {
		return nil
	}
	score := ""
	err := g.eachProcess(in, func(file string) error {
		b, err := os.ReadFile(file)
		if err == nil && score == "" {
			score = strings.TrimSpace(string(b))
		}
		return err
	})
	if err != nil {
		return err
	}
	in.saving.score = score
	return g.setScore(in, "1000")
}

func (g *GVisor) normalScore(in *gvInst) {
	if in.saving.score == "" {
		return
	}
	if err := g.setScore(in, in.saving.score); err != nil {
		slog.Warn("a sandbox is still the first to end when the node has no memory left", "sandbox", in.id, "err", err)
	}
	in.saving.score = ""
}

func (g *GVisor) setScore(in *gvInst, score string) error {
	return g.eachProcess(in, func(file string) error {
		fh, err := os.OpenFile(file, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, err = fh.WriteString(score + "\n")
		return errors.Join(err, fh.Close())
	})
}

// eachProcess calls do with the oom_score_adj of each process of the sandbox. It
// stands still, so no new ones come. One that ended is no error.
func (g *GVisor) eachProcess(in *gvInst, do func(file string) error) error {
	b, err := os.ReadFile(g.memoryFile(in, "cgroup.procs"))
	if err != nil && !gone(err) {
		return err
	}
	for _, pid := range strings.Fields(string(b)) {
		if err := do(filepath.Join("/", g.hostRoot, "proc", pid, "oom_score_adj")); err != nil && !gone(err) {
			return err
		}
	}
	return nil
}

// gone reports whether a file of a cgroup or of a process went away with it.
func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENODEV) || errors.Is(err, syscall.ESRCH)
}

// endRoom ends what beginRoom set, once the guest goes on under its own limit.
// Until the files in dir are on the disk, one that takes much more memory waits
// at memory.high: at its limit it would be killed for them. One with half its
// memory free has room for both. Caller holds in.saving.mu.
func (g *GVisor) endRoom(in *gvInst, dir string) {
	if in.saving.raised {
		return // it stands still, see lowerLimit
	}
	if g.usedMemory(in) > effectiveMemoryLimitBytes(in.spec)/2 {
		dropFiles(dir)
	}
	_ = g.setMemory(in, "memory.high", 0)
	if in.saving.place {
		in.saving.place = false
		<-g.room
	}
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

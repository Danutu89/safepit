package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// roomTest is a GVisor over a directory that looks like cgroup v2, with
// sandboxes of 256 MiB: their limit is 320 MiB.
type roomTest struct {
	*GVisor
	t     *testing.T
	store snapshot.SnapshotStore
	// on sees every runsc command before it returns.
	on func(ctx context.Context, cmd, id string) error
}

const roomTestLimit = 320

func newRoomTest(t *testing.T) *roomTest {
	r := &roomTest{t: t, store: diskStore(t)}
	r.GVisor = &GVisor{DataDir: t.TempDir(), TemplatesDir: t.TempDir(), hostRoot: t.TempDir()}
	r.Run = func(ctx context.Context, args ...string) error {
		id := args[len(args)-1]
		var err error
		cmd := ""
		for i, a := range args {
			switch a {
			case "pause", "resume", "checkpoint":
				cmd = a
			case "tar":
				cmd = a
			case "--file":
				err = os.WriteFile(args[i+1], nil, 0o600)
			}
		}
		if r.on != nil {
			return errors.Join(err, r.on(ctx, cmd, id))
		}
		return err
	}
	r.file("", "cgroup.controllers", "memory")
	return r
}

func (r *roomTest) path(id, name string) string {
	return filepath.Join(r.hostRoot, "sys/fs/cgroup", id, name)
}

func (r *roomTest) file(id, name, v string) {
	r.t.Helper()
	p := r.path(id, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(v), 0o644)); err != nil {
		r.t.Error(err)
	}
}

// uses sets what the guest holds and what the group has in all, in MiB.
func (r *roomTest) uses(id string, held, current int) {
	r.file(id, "memory.stat", fmt.Sprintf("anon %d\nfile 999999999999\nkernel 0\nshmem %d\n", 10<<20, (held-10)<<20))
	r.file(id, "memory.current", strconv.Itoa(current<<20))
}

func (r *roomTest) sandbox(id string, held int) *gvInst {
	r.t.Helper()
	in := r.newInst(Spec{ID: id, MemoryMiB: 256})
	if err := os.MkdirAll(in.dir, 0o700); err != nil {
		r.t.Fatal(err)
	}
	r.register(in)
	r.file(id, "memory.max", strconv.Itoa(roomTestLimit<<20))
	r.file(id, "memory.high", "max")
	r.uses(id, held, held)
	return in
}

// limits returns memory.high and memory.max in MiB.
func (r *roomTest) limits(id string) string {
	var out []string
	for _, name := range []string{"memory.high", "memory.max"} {
		b, err := os.ReadFile(r.path(id, name))
		s, _, _ := strings.Cut(string(b), "\n") // a file keeps the rest of a longer value
		if n, perr := strconv.Atoi(s); perr == nil {
			s = strconv.Itoa(n >> 20)
		}
		if err != nil {
			s = "none"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

const normalRoom = "max 320"

func (r *roomTest) wantNormal(id string) {
	r.t.Helper()
	if got := r.limits(id); got != normalRoom {
		r.t.Errorf("%s: memory.high and memory.max are %s, want %s", id, got, normalRoom)
	}
	if len(r.room) != 0 {
		r.t.Errorf("%d of the places for a save are still taken", len(r.room))
	}
}

// ops are the ways to save a sandbox.
func (r *roomTest) ops() map[string]func(ctx context.Context, id string) error {
	return map[string]func(ctx context.Context, id string) error{
		"named snapshot": func(ctx context.Context, id string) error {
			_, err := r.Save(ctx, id, r.store, "snapshots/"+id+"/", SaveOptions{})
			return err
		},
		"files only": func(ctx context.Context, id string) error {
			_, err := r.Save(ctx, id, r.store, "snapshots/"+id+"/", SaveOptions{RootOnly: true})
			return err
		},
		"fork": func(ctx context.Context, id string) error {
			_, err := r.Snapshot(ctx, id, r.store, "sandboxes/"+id+"/fork/")
			return err
		},
	}
}

func shortRoomTimes(t *testing.T, wait, grace time.Duration) {
	w, g := roomWait, roomGrace
	roomWait, roomGrace = wait, grace
	t.Cleanup(func() { roomWait, roomGrace = w, g })
}

// The sentry waits for the disk before it reaches the limit that kills, and the
// limit is over the sandbox's size only while the guest stands still.
func TestSaveRoomLimits(t *testing.T) {
	for _, tc := range []struct {
		held int
		want string // while runsc writes
	}{
		{60, "288 320"},
		{224, "288 320"},
		{225, "289 321"},
		{285, "349 381"},
		{320, "384 416"},
		{400, "384 416"}, // over its limit already: no more for that
	} {
		r := newRoomTest(t)
		for name, op := range r.ops() {
			in := r.sandbox("sb1", tc.held)
			if tc.held >= roomTestLimit { // what is over was not freed before, now it is
				r.uses("sb1", tc.held, 100)
			}
			wrote, resumed := "", ""
			r.on = func(_ context.Context, cmd, id string) error {
				switch cmd {
				case "tar", "checkpoint":
					wrote = r.limits(id)
				case "pause":
					if got := r.limits(id); got != normalRoom {
						t.Errorf("%s: limits %s before the guest stood still", name, got)
					}
				case "resume":
					resumed = r.limits(id)
				}
				return nil
			}
			if err := op(t.Context(), in.id); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if wrote != tc.want || resumed != normalRoom {
				t.Errorf("%s, guest holds %d MiB: limits %s during the save, want %s; then %s when it went on, want %s", name, tc.held, wrote, tc.want, resumed, normalRoom)
			}
			r.wantNormal(in.id)
		}
	}
}

// A sandbox that was paused is saved with one runsc and stays paused: it is
// being hibernated.
func TestSaveRoomOfAPausedSandbox(t *testing.T) {
	r := newRoomTest(t)
	r.sandbox("sb1", 285)
	if err := r.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	var cmds []string
	r.on = func(_ context.Context, cmd, id string) error {
		cmds = append(cmds, cmd+" "+r.limits(id))
		return nil
	}
	if err := r.ops()["fork"](t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"checkpoint 349 381"}; !slices.Equal(cmds, want) {
		t.Errorf("commands %q, want %q", cmds, want)
	}
	r.wantNormal("sb1")
	if err := r.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	cmds = nil
	if err := r.ops()["fork"](t.Context(), "sb1"); err != nil || len(cmds) != 3 {
		t.Errorf("after a resume: %q, %v", cmds, err)
	}
}

// What doesn't fit yet when the guest goes on gets its limit back by itself: as
// soon as it fits, and after roomGrace in any case.
func TestSaveRoomEndsByItself(t *testing.T) {
	for _, tc := range []struct {
		name string
		fits bool
	}{{"once it fits", true}, {"after the grace", false}} {
		t.Run(tc.name, func(t *testing.T) {
			grace := time.Minute
			if !tc.fits {
				grace = 300 * time.Millisecond
			}
			shortRoomTimes(t, 20*time.Millisecond, grace)
			r := newRoomTest(t)
			r.sandbox("sb1", 285)
			r.on = func(_ context.Context, cmd, id string) error {
				if cmd == "checkpoint" {
					r.uses(id, 285, 370)
				}
				return nil
			}
			if err := r.ops()["fork"](t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if tc.fits {
				// It waits at its size meanwhile, and is not killed there.
				if got := r.limits("sb1"); got != "318 381" {
					t.Errorf("limits %s of a guest that runs with room, want 318 381", got)
				}
				r.uses("sb1", 285, 300)
			}
			for end := time.Now().Add(10 * time.Second); r.limits("sb1") != normalRoom || len(r.room) > 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("the limits stay %s", r.limits("sb1"))
				}
			}
		})
	}
}

// Snapshots in a loop are no way to more memory: a new one neither adds to the
// room nor puts off its end.
func TestSaveRoomIsNotForKeeping(t *testing.T) {
	shortRoomTimes(t, time.Millisecond, time.Hour)
	r := newRoomTest(t)
	in := r.sandbox("sb1", 285)
	atResume := ""
	r.on = func(_ context.Context, cmd, id string) error {
		switch cmd {
		case "checkpoint": // the guest took all that it was given
			_, top, _ := strings.Cut(r.limits(id), " ")
			n, err := strconv.Atoi(top)
			if err != nil || n > roomTestLimit+saveRoomMiB+saveReserveMiB {
				t.Errorf("memory.max is %s MiB", top)
			}
			r.uses(id, n, n)
		case "resume":
			atResume = r.limits(id)
		}
		return nil
	}
	fork := r.ops()["fork"]
	if err := fork(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	in.saving.mu.Lock()
	until := in.saving.until
	in.saving.mu.Unlock()
	for range 5 {
		if err := fork(t.Context(), "sb1"); err != nil {
			t.Fatal(err)
		}
	}
	in.saving.mu.Lock()
	if until.IsZero() || !in.saving.until.Equal(until) {
		t.Errorf("the room ends at %v after more snapshots, at %v before", in.saving.until, until)
	}
	in.saving.until = time.Now() // its time has come, with a save under way
	in.saving.mu.Unlock()
	if err := fork(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if atResume != normalRoom {
		t.Errorf("limits %s when the guest went on after its time, want %s", atResume, normalRoom)
	}
	r.wantNormal("sb1")
}

// Saves of one sandbox at once take turns, so none ends the room of another.
func TestSaveRoomOfSavesAtOnce(t *testing.T) {
	r := newRoomTest(t)
	r.sandbox("sb1", 285)
	var inside atomic.Int32
	r.on = func(_ context.Context, cmd, id string) error {
		switch cmd {
		case "pause":
			if inside.Add(1) > 1 {
				t.Error("two saves of a sandbox at once")
			}
		case "resume":
			inside.Add(-1)
		default:
			time.Sleep(5 * time.Millisecond)
			if got := r.limits(id); got != "349 381" {
				t.Errorf("limits %s during runsc %s, want 349 381", got, cmd)
			}
		}
		return nil
	}
	var wg sync.WaitGroup
	for _, op := range []string{"fork", "named snapshot", "fork", "files only"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.ops()[op](t.Context(), "sb1"); err != nil {
				t.Errorf("%s: %v", op, err)
			}
		}()
	}
	wg.Wait()
	r.wantNormal("sb1")
}

// A save whose caller goes away in the middle is finished: the sentry writes on
// without runsc, and would do so at the old limit.
func TestSaveRoomOfACancelledSave(t *testing.T) {
	for name := range newRoomTest(t).ops() {
		r := newRoomTest(t)
		r.sandbox("sb1", 285)
		ctx, hangUp := context.WithCancel(t.Context())
		var did []string
		r.on = func(ctx context.Context, cmd, id string) error {
			did = append(did, cmd)
			hangUp()
			if ctx.Err() != nil {
				t.Errorf("%s: runsc %s is stopped with its caller", name, cmd)
			}
			return nil
		}
		_ = r.ops()[name](ctx, "sb1") // the disk store may take what was saved, or not
		if len(did) < 3 || did[0] != "pause" || did[len(did)-1] != "resume" {
			t.Errorf("%s: %q", name, did)
		}
		r.wantNormal("sb1")
		did = nil
		if err := r.ops()[name](ctx, "sb1"); !errors.Is(err, context.Canceled) || did != nil {
			t.Errorf("%s of a caller that is gone: %v, %q", name, err, did)
		}
	}
}

// The files of a save are on the disk before a guest with little memory left goes
// on, or what it takes next would get it killed. The others don't wait for that.
func TestSaveRoomWaitsForTheDisk(t *testing.T) {
	drop := dropFiles
	t.Cleanup(func() { dropFiles = drop })
	r := newRoomTest(t)
	for _, tc := range []struct {
		current int // after the save
		want    []string
	}{
		{160, []string{"pause", "checkpoint", "resume"}},
		{161, []string{"pause", "checkpoint", "drop", "resume"}},
	} {
		in := r.sandbox("sb1", 60)
		var did []string
		dropFiles = func(dir string) {
			if filepath.Dir(dir) != in.dir {
				t.Errorf("drops the files of %s", dir)
			}
			did = append(did, "drop")
		}
		r.on = func(_ context.Context, cmd, id string) error {
			if did = append(did, cmd); cmd == "checkpoint" {
				r.uses(id, 60, tc.current)
			}
			return nil
		}
		if err := r.ops()["fork"](t.Context(), "sb1"); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(did, tc.want) {
			t.Errorf("%d of %d MiB used after the save: %q, want %q", tc.current, roomTestLimit, did, tc.want)
		}
	}
}

func TestSaveRoomAfterAFailure(t *testing.T) {
	broken := errors.New("broken")
	for _, at := range []string{"pause", "checkpoint", "resume"} {
		r := newRoomTest(t)
		r.sandbox("sb1", 285)
		r.on = func(_ context.Context, cmd, id string) error {
			if cmd == at {
				return broken
			}
			return nil
		}
		if err := r.ops()["fork"](t.Context(), "sb1"); !errors.Is(err, broken) {
			t.Errorf("%s fails: %v", at, err)
		}
		r.wantNormal("sb1")
	}
	// The sandbox ends during its save, with its cgroup.
	r := newRoomTest(t)
	r.sandbox("sb1", 285)
	r.on = func(_ context.Context, cmd, id string) error {
		if cmd != "checkpoint" {
			return nil
		}
		return errors.Join(broken, os.RemoveAll(filepath.Dir(r.path(id, "memory.max"))))
	}
	if err := r.ops()["fork"](t.Context(), "sb1"); !errors.Is(err, broken) {
		t.Errorf("the sandbox ends: %v", err)
	}
	if got := r.limits("sb1"); got != "none none" || len(r.room) != 0 {
		t.Errorf("limits %s, %d places taken", got, len(r.room))
	}
}

// Only saveRooms sandboxes of a node get over their limits at once. The next one
// waits, and its guest runs meanwhile.
func TestSaveRoomsOfANode(t *testing.T) {
	r := newRoomTest(t)
	writing, goOn := make(chan string, saveRooms+2), make(chan struct{})
	var paused sync.Map
	r.on = func(_ context.Context, cmd, id string) error {
		switch cmd {
		case "pause":
			paused.Store(id, true)
		case "checkpoint":
			writing <- id
			if id != "small" {
				<-goOn
			}
		}
		return nil
	}
	fork := r.ops()["fork"]
	var wg sync.WaitGroup
	for i := range saveRooms {
		id := fmt.Sprintf("sb%d", i)
		r.sandbox(id, 285)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fork(t.Context(), id); err != nil {
				t.Error(err)
			}
		}()
	}
	for range saveRooms {
		<-writing
	}
	r.sandbox("next", 285)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := fork(ctx, "next"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("one more than the places: %v", err)
	}
	if _, ok := paused.Load("next"); ok || r.limits("next") != normalRoom {
		t.Errorf("the one that waits is paused: %v, limits %s", ok, r.limits("next"))
	}
	r.sandbox("small", 60)
	if err := fork(t.Context(), "small"); err != nil {
		t.Errorf("one that needs no room: %v", err)
	}
	close(goOn)
	wg.Wait()
	if err := fork(t.Context(), "next"); err != nil {
		t.Error(err)
	}
	for _, id := range []string{"sb0", "sb1", "sb2", "sb3", "next", "small"} {
		r.wantNormal(id)
	}
}

// cgroup v1 has no memory.high, and a test or a rootless node no cgroup: a save
// changes nothing there and makes no file.
func TestSaveRoomWithoutCgroupV2(t *testing.T) {
	for _, v1 := range []bool{true, false} {
		r := newRoomTest(t)
		if err := os.RemoveAll(filepath.Join(r.hostRoot, "sys")); err != nil {
			t.Fatal(err)
		}
		in := r.newInst(Spec{ID: "sb1", MemoryMiB: 256})
		if err := os.MkdirAll(in.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		r.register(in)
		var want []string
		if v1 {
			for name, v := range map[string]string{"memory.limit_in_bytes": "335544320", "memory.stat": "cache 1\nrss 300000000\nshmem 299999999\n", "memory.oom_control": "oom_kill 0"} {
				r.file("memory/sb1", name, v)
				want = append(want, name)
			}
		}
		r.roomOnce.Do(func() { r.room = make(chan struct{}) }) // no place is free, and none is asked for
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		for name, op := range r.ops() {
			if err := op(ctx, "sb1"); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		var got []string
		es, _ := os.ReadDir(filepath.Dir(r.path("memory/sb1", "x")))
		for _, e := range es {
			got = append(got, e.Name())
		}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("cgroup v1 %v: files %v, want %v", v1, got, want)
		}
		if b, err := os.ReadFile(r.path("memory/sb1", "memory.limit_in_bytes")); v1 && (err != nil || string(b) != "335544320") {
			t.Errorf("memory.limit_in_bytes is %s, %v", b, err)
		}
		if v1 {
			continue
		}
		if _, err := os.Stat(filepath.Join(r.hostRoot, "sys")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("without a cgroup one was made: %v", err)
		}
	}
}

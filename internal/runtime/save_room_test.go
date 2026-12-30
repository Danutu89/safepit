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
	r.file(id, "cgroup.procs", "7"+id[len(id)-1:]+"\n9999\n") // the second one ended
	score := r.score(id)
	if err := errors.Join(os.MkdirAll(filepath.Dir(score), 0o755), os.WriteFile(score, []byte("-10\n"), 0o644)); err != nil {
		r.t.Fatal(err)
	}
	return in
}

// score is the oom_score_adj of the sandbox's process.
func (r *roomTest) score(id string) string {
	return filepath.Join(r.hostRoot, "proc", "7"+id[len(id)-1:], "oom_score_adj")
}

// diesFirst reports whether the kernel would end the sandbox before any other.
func (r *roomTest) diesFirst(id string) bool {
	r.t.Helper()
	b, err := os.ReadFile(r.score(id))
	s, _, _ := strings.Cut(string(b), "\n")
	if err != nil || s != "1000" && s != "-10" {
		r.t.Errorf("%s: oom_score_adj is %q, %v", id, s, err)
	}
	return s == "1000"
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
	if r.diesFirst(id) {
		r.t.Errorf("%s: the kernel still ends it first", id)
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

func shortRoomWait(t *testing.T, wait time.Duration) {
	w := roomWait
	roomWait = wait
	t.Cleanup(func() { roomWait = w })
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
					if over := !strings.HasSuffix(wrote, " 320"); r.diesFirst(id) != over {
						t.Errorf("%s, guest holds %d MiB: over its limit %v, but the kernel ends it first: %v", name, tc.held, over, !over)
					}
				case "pause":
					if got := r.limits(id); got != normalRoom {
						t.Errorf("%s: limits %s before the guest stood still", name, got)
					}
				case "resume":
					_, resumed, _ = strings.Cut(r.limits(id), " ")
				}
				return nil
			}
			if err := op(t.Context(), in.id); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if wrote != tc.want || resumed != "320" {
				t.Errorf("%s, guest holds %d MiB: limits %s during the save, want %s; memory.max %s when it went on, want 320", name, tc.held, wrote, tc.want, resumed)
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

// The guest stands still until its memory fits in its limit, and no longer than
// roomWait: then the limit is back even if that ends the sandbox.
func TestSaveRoomWaitsForTheLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		fits bool
	}{{"until it fits", true}, {"no longer than that", false}} {
		t.Run(tc.name, func(t *testing.T) {
			shortRoomWait(t, time.Minute)
			if !tc.fits {
				shortRoomWait(t, 50*time.Millisecond)
			}
			r := newRoomTest(t)
			r.sandbox("sb1", 285)
			waited := false
			r.on = func(_ context.Context, cmd, id string) error {
				switch cmd {
				case "checkpoint":
					r.uses(id, 285, 370)
					if tc.fits {
						go func() {
							time.Sleep(30 * time.Millisecond)
							// It waits at its size, and nothing kills it there.
							waited = r.limits(id) == "318 381"
							r.uses(id, 285, 300)
						}()
					}
				case "resume":
					if got := r.limits(id); got != "318 320" {
						t.Errorf("limits %s when the guest goes on, want 318 320", got)
					}
				}
				return nil
			}
			if err := r.ops()["fork"](t.Context(), "sb1"); err != nil {
				t.Fatal(err)
			}
			if tc.fits && !waited {
				t.Error("it did not wait with the room it had")
			}
			r.wantNormal("sb1")
		})
	}
}

// Snapshots in a loop are no way to more memory: the guest never runs over its
// limit, and what it is over during a save has a ceiling.
func TestSaveRoomIsNotForKeeping(t *testing.T) {
	shortRoomWait(t, time.Millisecond)
	r := newRoomTest(t)
	r.sandbox("sb1", 285)
	r.on = func(_ context.Context, cmd, id string) error {
		_, top, _ := strings.Cut(r.limits(id), " ")
		n, err := strconv.Atoi(top)
		switch {
		case err != nil || n > roomTestLimit+saveRoomMiB+saveReserveMiB:
			t.Errorf("memory.max is %s MiB during runsc %s", top, cmd)
		case cmd == "checkpoint" || cmd == "tar":
			r.uses(id, n, n) // all that it was given
		case n != roomTestLimit:
			t.Errorf("memory.max is %d MiB at runsc %s", n, cmd)
		}
		return nil
	}
	for range 6 {
		for name, op := range r.ops() {
			if err := op(t.Context(), "sb1"); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			r.wantNormal("sb1")
		}
	}
}

// A guest whose limit can't be put back doesn't go on: it stands still with all it
// has, until a resume or a hibernation that can. Destroy ends that too.
func TestSaveRoomThatStaysRaised(t *testing.T) {
	shortRoomWait(t, 20*time.Millisecond)
	for _, end := range []string{"once more in time", "resume", "hibernate", "destroy"} {
		r := newRoomTest(t)
		r.sandbox("sb1", 285)
		limit := r.path("sb1", "memory.max")
		var cmds []string
		r.on = func(_ context.Context, cmd, id string) error {
			if cmd == "" {
				return nil // Destroy's
			}
			cmds = append(cmds, cmd)
			if cmd == "checkpoint" && len(cmds) == 2 { // nobody can write a directory, root neither
				if err := errors.Join(os.Rename(limit, limit+".old"), os.Symlink(t.TempDir(), limit)); err != nil {
					t.Error(err)
				}
				if end == "once more in time" {
					go func() {
						time.Sleep(5 * time.Millisecond)
						_ = os.Rename(limit+".old", limit) // in one step: without the file the sandbox is gone
					}()
				}
			}
			return nil
		}
		if end == "once more in time" {
			roomWait = 10 * time.Second
			if err := r.ops()["fork"](t.Context(), "sb1"); err != nil {
				t.Errorf("%s: %v", end, err)
			}
			r.wantNormal("sb1")
			roomWait = 20 * time.Millisecond
			continue
		}
		err := r.ops()["fork"](t.Context(), "sb1")
		if err == nil || !strings.Contains(err.Error(), "stands still") {
			t.Errorf("the limit can't be put back: %v", err)
		}
		if want := []string{"pause", "checkpoint"}; !slices.Equal(cmds, want) {
			t.Errorf("commands %q, want %q", cmds, want)
		}
		if err := r.Resume(t.Context(), "sb1"); err == nil || len(cmds) != 2 {
			t.Errorf("resumed with a raised limit: %v, %q", err, cmds)
		}
		if len(r.room) != 1 || !r.diesFirst("sb1") {
			t.Errorf("one sandbox over its limit: %d places taken, the kernel ends it first: %v", len(r.room), r.diesFirst("sb1"))
		}
		if end == "destroy" {
			if err := r.Destroy(t.Context(), "sb1"); err != nil || len(r.room) != 0 {
				t.Errorf("destroy: %v, %d places taken", err, len(r.room))
			}
			continue
		}
		if err := os.Rename(limit+".old", limit); err != nil {
			t.Fatal(err)
		}
		if end == "hibernate" { // it has its place already
			if err := errors.Join(r.Pause(t.Context(), "sb1"), r.ops()["fork"](t.Context(), "sb1")); err != nil {
				t.Error(err)
			}
			if want := []string{"pause", "checkpoint", "checkpoint"}; !slices.Equal(cmds, want) {
				t.Errorf("commands %q, want %q", cmds, want)
			}
			r.wantNormal("sb1")
			continue
		}
		// As a client gets it going: the node thinks that it runs.
		if err := errors.Join(r.Pause(t.Context(), "sb1"), r.Resume(t.Context(), "sb1")); err != nil {
			t.Error(err)
		}
		if want := []string{"pause", "checkpoint", "resume"}; !slices.Equal(cmds, want) {
			t.Errorf("commands %q, want %q", cmds, want)
		}
		r.wantNormal("sb1")
	}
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

// While the files of a save are not on the disk, a guest with little memory left
// runs with memory.high: what it takes next would get it killed otherwise. It
// stands still for them only if its limit was raised.
func TestSaveRoomWaitsForTheDisk(t *testing.T) {
	drop := dropFiles
	t.Cleanup(func() { dropFiles = drop })
	r := newRoomTest(t)
	for _, tc := range []struct {
		held, current int // after the save
		want          []string
	}{
		{60, 160, []string{"pause", "checkpoint", "resume"}},
		{60, 161, []string{"pause", "checkpoint", "resume", "drop 288 320"}},
		{285, 300, []string{"pause", "checkpoint", "drop 349 381", "resume", "drop 318 320"}},
	} {
		in := r.sandbox("sb1", tc.held)
		var did []string
		dropFiles = func(dir string) {
			if filepath.Dir(dir) != in.dir {
				t.Errorf("drops the files of %s", dir)
			}
			did = append(did, "drop "+r.limits("sb1"))
		}
		r.on = func(_ context.Context, cmd, id string) error {
			if did = append(did, cmd); cmd == "checkpoint" {
				r.uses(id, tc.held, tc.current)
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
	// What didn't resume is paused and resumed anew by the next save: for the node
	// it runs.
	r := newRoomTest(t)
	r.sandbox("sb1", 285)
	var cmds []string
	r.on = func(_ context.Context, cmd, id string) error {
		if cmds = append(cmds, cmd); len(cmds) == 3 {
			return broken
		}
		return nil
	}
	if err := r.ops()["fork"](t.Context(), "sb1"); !errors.Is(err, broken) {
		t.Error(err)
	}
	if err := r.ops()["fork"](t.Context(), "sb1"); err != nil || len(cmds) != 6 || cmds[3] != "pause" {
		t.Errorf("after a failed resume: %q, %v", cmds, err)
	}
	// The sandbox ends during its save, with its cgroup.
	r = newRoomTest(t)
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

// Where the kernel can't be told to end the sandbox before its neighbours, it gets
// no higher limit.
func TestSaveRoomNotAtTheCostOfOthers(t *testing.T) {
	r := newRoomTest(t)
	r.sandbox("sb1", 285)
	if err := errors.Join(os.Remove(r.score("sb1")), os.Mkdir(r.score("sb1"), 0o755)); err != nil {
		t.Fatal(err)
	}
	r.on = func(_ context.Context, cmd, id string) error {
		if got := r.limits(id); got != normalRoom {
			t.Errorf("limits %s during runsc %s, want %s", got, cmd, normalRoom)
		}
		return nil
	}
	if err := r.ops()["fork"](t.Context(), "sb1"); err != nil {
		t.Error(err)
	}
	if len(r.room) != 0 {
		t.Errorf("%d places taken", len(r.room))
	}
}

// takeRooms has other sandboxes take every place, and returns what gives one back.
func (r *roomTest) takeRooms() (giveBack func()) {
	r.roomOnce.Do(func() { r.room = make(chan struct{}, saveRooms) })
	for range saveRooms {
		r.room <- struct{}{}
	}
	return func() { <-r.room }
}

// A guest that took memory between the look at it and its pause waits for a place
// standing still, but not for longer than its caller does.
func TestSaveRoomOfAGuestThatGrew(t *testing.T) {
	for _, free := range []bool{true, false} {
		r := newRoomTest(t)
		r.sandbox("sb1", 60)
		giveBack := r.takeRooms()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var did []string
		r.on = func(_ context.Context, cmd, id string) error {
			if did = append(did, cmd+" "+r.limits(id)); cmd == "pause" {
				r.uses(id, 285, 285)
				time.AfterFunc(20*time.Millisecond, func() {
					if free {
						giveBack()
					} else {
						cancel()
					}
				})
			}
			return nil
		}
		err := r.ops()["fork"](ctx, "sb1")
		want := []string{"pause max 320", "checkpoint 349 381", "resume 318 320"}
		if !free {
			want = []string{"pause max 320", "resume max 320"}
		}
		if free == (err != nil) || !free && !errors.Is(err, context.Canceled) || !slices.Equal(did, want) {
			t.Errorf("a place gets free %v: %q, want %q; %v", free, did, want, err)
		}
		if n := len(r.room); r.limits("sb1") != normalRoom || free && n != saveRooms-1 || !free && n != saveRooms {
			t.Errorf("a place gets free %v: limits %s, %d places taken", free, r.limits("sb1"), n)
		}
	}
}

// A pause or a resume during a save comes after it: the guest is left as the last
// one wants it.
func TestSaveRoomOfAPauseDuringASave(t *testing.T) {
	r := newRoomTest(t)
	r.sandbox("sb1", 285)
	var mu sync.Mutex
	var did []string
	writing := make(chan struct{})
	r.on = func(_ context.Context, cmd, id string) error {
		if cmd == "checkpoint" {
			close(writing)
			time.Sleep(20 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		did = append(did, cmd)
		return nil
	}
	saved := make(chan error, 1)
	go func() { saved <- r.ops()["fork"](t.Context(), "sb1") }()
	<-writing
	if err := errors.Join(r.Pause(t.Context(), "sb1"), <-saved); err != nil {
		t.Fatal(err)
	}
	if want := []string{"pause", "checkpoint", "resume", "pause"}; !slices.Equal(did, want) {
		t.Errorf("%q, want %q", did, want)
	}
	r.wantNormal("sb1")
}

// A sandbox that is deleted during its save, or while that waits for a place,
// leaves no place taken, and nothing waits for ever.
func TestSaveRoomOfADestroyedSandbox(t *testing.T) {
	r := newRoomTest(t)
	in := r.sandbox("sb1", 285)
	writing, killed := make(chan struct{}), make(chan struct{})
	r.Run = func(_ context.Context, args ...string) error {
		switch {
		case slices.Contains(args, "checkpoint"):
			close(writing)
			<-killed
			return errors.New("urpc method failed: EOF")
		case slices.Contains(args, "resume"):
			return errors.New("connection refused")
		case slices.Contains(args, "kill"):
			close(killed)
		case slices.Contains(args, "delete"):
			return os.RemoveAll(filepath.Dir(r.path("sb1", "x")))
		}
		return nil
	}
	saved := make(chan error, 1)
	go func() { saved <- r.ops()["fork"](t.Context(), "sb1") }()
	<-writing
	if err := r.Destroy(t.Context(), "sb1"); err != nil {
		t.Error(err)
	}
	if err := <-saved; err == nil {
		t.Error("the save of a deleted sandbox worked")
	}
	if _, err := os.Stat(in.dir); !errors.Is(err, os.ErrNotExist) || len(r.room) != 0 {
		t.Errorf("left: %s (%v), %d places taken", in.dir, err, len(r.room))
	}

	r = newRoomTest(t)
	r.sandbox("sb1", 285)
	giveBack := r.takeRooms()
	go func() { saved <- r.ops()["fork"](t.Context(), "sb1") }()
	for r.sandboxFree("sb1") {
		time.Sleep(time.Millisecond)
	}
	gone := make(chan error, 1)
	go func() { gone <- r.Destroy(t.Context(), "sb1") }()
	time.AfterFunc(20*time.Millisecond, giveBack)
	if err := <-gone; err != nil {
		t.Error(err)
	}
	<-saved
	if len(r.room) != saveRooms-1 {
		t.Errorf("%d places taken, want the %d of others", len(r.room), saveRooms-1)
	}
}

// sandboxFree reports whether no save holds the sandbox.
func (r *roomTest) sandboxFree(id string) bool {
	in, err := r.get(id)
	if err != nil || !in.saving.mu.TryLock() {
		return false
	}
	in.saving.mu.Unlock()
	return true
}

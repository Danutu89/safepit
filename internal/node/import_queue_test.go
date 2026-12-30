package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/oci/ocitest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

func (t *importTurn) runs() bool {
	select {
	case <-t.ready:
		return true
	default:
		return false
	}
}

// ask is enter without the wait.
func (q *imports) ask(owner string) *importTurn {
	t := &importTurn{owner: owner, ready: make(chan struct{})}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waiting = append(q.waiting, t)
	q.next()
	return t
}

func TestImportPlaces(t *testing.T) {
	q := newImports()
	var l []*importTurn
	ask := func(owners ...string) {
		for _, o := range owners {
			l = append(l, q.ask(o))
		}
	}
	want := func(want string) {
		t.Helper()
		got := ""
		for _, x := range l {
			got += map[bool]string{true: "r", false: "."}[x.runs()]
		}
		if got != want {
			t.Fatalf("running: %s, want %s", got, want)
		}
	}
	// a never has more than two places, however many it asks for first.
	ask("a", "a", "a", "a", "b", "c", "c")
	want("rr..rr.")
	q.leave(l[0]) // of a's, the first that waits
	want("rrr.rr.")
	q.leave(l[1])
	want("rrrrrr.")
	q.leave(l[3])
	want("rrrrrrr")
	for _, x := range l {
		q.leave(x)
	}
	if len(q.running)+len(q.waiting) != 0 {
		t.Fatalf("left: %d and %d", len(q.running), len(q.waiting))
	}
	// Without owners, from an older gateway, there are only the places.
	l = nil
	ask("", "", "", "", "")
	want("rrrr.")
	// One that gives up is gone at once, and takes no place later.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := q.enter(ctx, "b"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	q.leave(l[4])
	q.leave(l[0])
	if len(q.waiting) != 0 || len(q.running) != 3 {
		t.Fatalf("%d run, %d wait", len(q.running), len(q.waiting))
	}
}

func fastRoom(t *testing.T) {
	old := importRoomPoll
	importRoomPoll = time.Millisecond
	t.Cleanup(func() { importRoomPoll = old })
}

// The room for a layer is counted with all that is on its way, not alone.
func TestImportRoom(t *testing.T) {
	fastRoom(t)
	q := newImports()
	var free atomic.Int64
	free.Store(100)
	full := errors.New("full")
	fits := func(n int64) error {
		if n > free.Load() {
			return full
		}
		return nil
	}
	take := func(x *importTurn, size int64) (func(int64), error) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		return q.take(ctx, x, size, fits)
	}
	first, second := q.ask("a"), q.ask("b")
	came, err := take(first, 60)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []*importTurn{first, second} {
		if _, err := take(x, 60); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("60 more in 100, with 60 on their way: %v", err)
		}
	}
	free.Add(-30) // half of them came
	came(30)
	other, err := take(second, 40)
	if err != nil {
		t.Errorf("40 more in 70, with 30 on their way: %v", err)
	}
	other(40)
	came(30)
	// Nothing is on its way: the oldest has to know, the other waits for it.
	if _, err := take(first, 71); !errors.Is(err, full) {
		t.Errorf("the oldest: %v", err)
	}
	if _, err := take(second, 71); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the other: %v", err)
	}
	q.leave(first)
	if _, err := take(second, 71); !errors.Is(err, full) {
		t.Errorf("the other, now alone: %v", err)
	}
	// What is announced and never comes holds nobody up for good.
	third := q.ask("a")
	q.hold(70)
	third.since = time.Now().Add(-importPatience - time.Second)
	if _, err := take(third, 50); err != nil {
		t.Errorf("after a long wait: %v", err)
	}
	if q.coming != 120 {
		t.Errorf("%d are on their way", q.coming)
	}
}

// slowRegistry has images whose layers come only when open is closed.
func slowRegistry(t *testing.T) (ref string, asked *atomic.Int64, open chan struct{}) {
	t.Helper()
	image := ocitest.Image(t, nil, map[string]string{"f": "slow"})
	host, name, _ := strings.Cut(image, "/")
	asked, open = &atomic.Int64{}, make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res, err := http.Get("http://" + host + r.URL.Path)
		if err != nil {
			t.Error(err)
			return
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if strings.Contains(r.URL.Path, "/blobs/") && b[0] != '{' { // a layer
			asked.Add(1)
			select {
			case <-open:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://") + "/" + name, asked, open
}

// writingRuntime sees how many images are written at once.
type writingRuntime struct {
	*saveRuntime
	now, most atomic.Int64
}

func (r *writingRuntime) SaveTree(ctx context.Context, dir string, spec runtime.Spec, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	r.most.Store(max(r.most.Load(), r.now.Add(1)))
	defer r.now.Add(-1)
	time.Sleep(5 * time.Millisecond)
	return r.saveRuntime.SaveTree(ctx, dir, spec, store, prefix)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never: " + what)
		}
	}
}

// Imports that wait for their registry hold up neither other owners nor, with
// one of them, the same one.
func TestImportBesideStuckOnes(t *testing.T) {
	n, rt := newSaveNode(t, Config{StateDir: t.TempDir(), EgressHostAccess: true, EgressAllowPrivate: true})
	seen := &writingRuntime{saveRuntime: rt}
	n.cfg.Runtime = seen
	quick := ocitest.Image(t, nil, map[string]string{"f": "quick"})
	stuck, asked, open := slowRegistry(t)
	ended := make(chan error, 10)
	begin := func(ctx context.Context, id, owner, ref string) {
		go func() {
			_, err := n.ImportSnapshot(ctx, id, proto.NodeImportRequest{Image: ref, Owner: owner})
			ended <- err
		}()
	}
	begin(t.Context(), "s0", "a", stuck)
	eventually(t, "the first asks for its layer", func() bool { return asked.Load() == 1 })
	if _, err := n.ImportSnapshot(t.Context(), "q0", proto.NodeImportRequest{Image: quick, Owner: "a"}); err != nil {
		t.Fatalf("beside one that is stuck, of the same owner: %v", err)
	}
	gone, cancel := context.WithCancel(t.Context())
	begin(gone, "s1", "a", stuck)
	eventually(t, "the second asks for its layer", func() bool { return asked.Load() == 2 })
	begin(t.Context(), "s2", "a", stuck)
	for i := range 6 {
		if _, err := n.ImportSnapshot(t.Context(), fmt.Sprint("q1", i), proto.NodeImportRequest{Image: quick, Owner: "b"}); err != nil {
			t.Fatalf("beside three that are stuck, of another owner: %v", err)
		}
	}
	if asked.Load() != 2 {
		t.Errorf("%d imports of one owner ran at once", asked.Load())
	}
	cancel()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Errorf("the one that was given up: %v", err)
	}
	eventually(t, "the third has its place", func() bool { return asked.Load() == 3 })
	// All that can finish at once do, and write one after another.
	for i := range 4 {
		begin(t.Context(), fmt.Sprint("s3", i), fmt.Sprint("c", i), stuck)
	}
	close(open)
	for range 6 {
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}
	if seen.most.Load() != 1 {
		t.Errorf("%d images were written at once", seen.most.Load())
	}
	if left, _ := os.ReadDir(n.workDir); len(left) != 0 {
		t.Errorf("left on the disk: %v", left)
	}
	if n.imports.coming != 0 || len(n.imports.running)+len(n.imports.waiting) != 0 {
		t.Errorf("left in the queue: %+v", n.imports)
	}
}

// The wait for a turn is bounded, and so is the import, each on its own.
func TestImportTakesTooLong(t *testing.T) {
	wait, own := importWait, importTime
	t.Cleanup(func() { importWait, importTime = wait, own })
	n, _ := newSaveNode(t, Config{StateDir: t.TempDir(), EgressHostAccess: true, EgressAllowPrivate: true})
	stuck, _, _ := slowRegistry(t)
	var turns []*importTurn
	for range importPlaces {
		turns = append(turns, n.imports.ask(""))
	}
	importWait = 20 * time.Millisecond
	if _, err := n.ImportSnapshot(t.Context(), "img", proto.NodeImportRequest{Image: stuck}); !errors.Is(err, errImportsBusy) {
		t.Errorf("without a place: %v", err)
	}
	importWait, importTime = time.Minute, 300*time.Millisecond
	at := time.Now()
	time.AfterFunc(400*time.Millisecond, func() { n.imports.leave(turns[0]) })
	if _, err := n.ImportSnapshot(t.Context(), "img", proto.NodeImportRequest{Image: stuck}); !errors.Is(err, errImportSlow) {
		t.Errorf("a stuck one: %v", err)
	}
	if d := time.Since(at); d < 700*time.Millisecond {
		t.Errorf("ended after %v: the wait was counted", d)
	}
	if left, _ := os.ReadDir(n.workDir); len(left) != 0 || slices.Contains(blobs(t, n, "snapshots/img/"), "manifest.json") {
		t.Errorf("left: %v", left)
	}
}

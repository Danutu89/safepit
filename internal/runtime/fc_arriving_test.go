package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not after 10 s: %s", what)
		}
	}
}

// guestWants does what Firecracker does for a request that touches a piece.
func guestWants(t *testing.T, table string, i int64) {
	t.Helper()
	fh, err := os.OpenFile(table, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if err := (&arrivingTable{fh}).set(i, pieceWanted); err != nil {
		t.Fatal(err)
	}
}

func pieceState(t *testing.T, table string, i int64) uint32 {
	t.Helper()
	b, err := os.ReadFile(table)
	if err != nil {
		t.Fatal(err)
	}
	return binary.NativeEndian.Uint32(b[4*(i+1):])
}

// The table is what docs/api_requests/block-arriving.md of our Firecracker says.
func TestArrivingTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disk.arriving")
	table, err := newArrivingTable(path, 5<<20+1, 1<<20, []int64{0, 3, 5})
	if err != nil {
		t.Fatal(err)
	}
	words := func() []uint32 {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]uint32, len(b)/4)
		for i := range out {
			out[i] = binary.NativeEndian.Uint32(b[4*i:])
		}
		return out
	}
	check := func(want ...uint32) {
		t.Helper()
		got := words()
		if len(got) != len(want) {
			t.Fatalf("%v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%v, want %v", got, want)
			}
		}
	}
	// The size of a piece, then 0 for one that is missing and 1 for one that is there.
	check(1<<20, 0, 1, 1, 0, 1, 0)
	if err := table.set(3, piecePresent); err != nil {
		t.Fatal(err)
	}
	guestWants(t, path, 5)
	check(1<<20, 0, 1, 1, 1, 1, 3)
	b := make([]byte, 4*6)
	if err := table.read(b); err != nil || binary.NativeEndian.Uint32(b[4*5:]) != pieceWanted {
		t.Errorf("read %v, %v", b, err)
	}
	for _, c := range []struct {
		size, piece int64
		missing     []int64
	}{{0, 4096, nil}, {4096, 0, nil}, {4096, 1 << 32, nil}, {4096, 4096, []int64{1}}, {4096, 4096, []int64{-1}}} {
		if _, err := newArrivingTable(path+".bad", c.size, c.piece, c.missing); err == nil {
			t.Errorf("a table for %+v", c)
		}
	}
	if _, err := newArrivingTable(path, 4096, 4096, nil); err == nil {
		t.Error("it wrote in a file that was there")
	}
}

// slowBlocks is a file in a store where nobody gets a block before may, except who
// asks for that one.
type slowBlocks struct {
	data   []byte
	blocks []int64
	may    chan struct{}
	fail   error
	reads  atomic.Int32
}

func (s *slowBlocks) Size() int64      { return int64(len(s.data)) }
func (s *slowBlocks) BlockSize() int64 { return 1 << 20 }
func (s *slowBlocks) Blocks() []int64  { return s.blocks }

func (s *slowBlocks) block(i int64) []byte {
	return s.data[i<<20 : min((i+1)<<20, int64(len(s.data)))]
}

func (s *slowBlocks) Read(_ context.Context, i int64, put func([]byte) error) error {
	s.reads.Add(1)
	if s.fail != nil {
		return s.fail
	}
	return put(s.block(i))
}

func (s *slowBlocks) ReadAll(ctx context.Context, _ []int64, have func(int64) bool, put func(int64, []byte) error) error {
	select {
	case <-s.may:
	case <-ctx.Done():
		return ctx.Err()
	}
	for _, i := range s.blocks {
		if !have(i) {
			if err := put(i, s.block(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func newSlowBlocks() *slowBlocks {
	s := &slowBlocks{data: make([]byte, 6<<20+4096), blocks: []int64{0, 2, 3, 6}, may: make(chan struct{})}
	for _, i := range s.blocks {
		b := s.block(i)
		for off := 0; off < len(b); off += 8192 {
			b[off] = byte(i + 1)
		}
	}
	return s
}

func startSlow(t *testing.T, s *slowBlocks) (a *arrival, disk string) {
	t.Helper()
	l := fcLayout{dir: t.TempDir()}
	a, err := (&Firecracker{}).arrive(t.Context(), l, "sb", "disk", s, func() {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.stop)
	return a, l.hostPath("disk")
}

func TestPiecesThatTheGuestWaitsForComeFirst(t *testing.T) {
	s := newSlowBlocks()
	a, disk := startSlow(t, s)
	table := disk + arrivingSuffix
	if st, err := os.Stat(disk); err != nil || st.Size() != s.Size() {
		t.Fatalf("the disk does not have its size from the start: %v, %v", st, err)
	}
	// What has no data is there from the start.
	for i, want := range []uint32{0, 1, 0, 0, 1, 1, 0} {
		if got := pieceState(t, table, int64(i)); got != want {
			t.Errorf("piece %d is %d, want %d", i, got, want)
		}
	}
	for _, i := range []int64{3, 6} {
		guestWants(t, table, i)
		eventually(t, "a piece that the guest waits for", func() bool { return pieceState(t, table, i) == piecePresent })
		b, err := os.ReadFile(disk)
		if err != nil {
			t.Fatal(err)
		}
		if got := b[i<<20 : min((i+1)<<20, int64(len(b)))]; !bytes.Equal(got, s.block(i)) {
			t.Errorf("piece %d is said to be there, and is not", i)
		}
	}
	if !a.pending() || pieceState(t, table, 0) != pieceMissing {
		t.Error("more came than was asked for")
	}
	// What the guest writes in a piece that is there stays.
	fh, err := os.OpenFile(disk, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteAt([]byte("GUEST"), 3<<20); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	copy(s.data[3<<20:], "OTHER")
	close(s.may)
	if err := a.wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	copy(s.data[3<<20:], "GUEST")
	if b, err := os.ReadFile(disk); err != nil || !bytes.Equal(b, s.data) {
		t.Errorf("the disk differs, %v", err)
	}
	if _, err := os.Lstat(table); err == nil {
		t.Error("the table is left")
	}
	if n := s.reads.Load(); n != 2 {
		t.Errorf("%d pieces were asked for one by one, want 2", n)
	}
}

func TestPiecesThatDoNotCome(t *testing.T) {
	gone := errors.New("the bucket is gone")
	for name, c := range map[string]struct {
		table func(t *testing.T, path string)
		fail  error
		want  string
	}{
		"the store fails":        {func(t *testing.T, p string) { guestWants(t, p, 2) }, gone, gone.Error()},
		"the VMM gave up":        {func(t *testing.T, p string) { setState(t, p, 2, pieceFailed) }, nil, "did not come in time"},
		"the VMM cuts the table": {func(t *testing.T, p string) { os.Truncate(p, 8) }, nil, "the table of its pieces"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSlowBlocks()
			s.fail = c.fail
			a, disk := startSlow(t, s)
			c.table(t, disk+arrivingSuffix)
			eventually(t, "the end", func() bool { return closed(a.whole) })
			if err := a.wait(t.Context()); err == nil || !strings.Contains(err.Error(), c.want) || !a.failed() {
				t.Errorf("got %v", err)
			}
		})
	}
}

func setState(t *testing.T, path string, i int64, state uint32) {
	t.Helper()
	fh, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if err := (&arrivingTable{fh}).set(i, state); err != nil {
		t.Fatal(err)
	}
}

// The node gives up before Firecracker tells the guest of an I/O error.
func TestAPieceThatTakesTooLong(t *testing.T) {
	s := newSlowBlocks()
	never := make(chan struct{})
	defer close(never)
	l := fcLayout{dir: t.TempDir()}
	path := l.hostPath("disk")
	table, err := newArrivingTable(path+arrivingSuffix, s.Size(), s.BlockSize(), s.blocks)
	if err != nil {
		t.Fatal(err)
	}
	defer table.file.Close()
	a := &arrival{from: s, table: table, state: make([]atomic.Uint32, 7), limit: 20 * time.Millisecond}
	guestWants(t, path+arrivingSuffix, 2)
	asked := 0
	if err := a.watch(never, func(int64) { asked++ }); err == nil || !strings.Contains(err.Error(), "piece 2 did not come in time") || asked != 1 {
		t.Errorf("asked %d times, %v", asked, err)
	}
	if arrivalLimit >= time.Minute {
		t.Error("Firecracker gives the guest an error after a minute")
	}
}

// heldDisk is a node with our Firecracker, and a bucket that keeps the disk of m
// until release. The memory waits for its pager.
func heldDisk(t *testing.T, version string) (f *Firecracker, ctl *fakeVMMCtl, pagers chan *testPager, open func(...func(*snapshot.S3Config)) *snapshot.S3, m *snapshot.Manifest, disk []byte, pass *atomic.Bool, held chan struct{}, release func()) {
	t.Helper()
	f, ctl, pagers = pagedFirecracker(t)
	f.FirecrackerVersion = version
	bucket, open := newFakeS3(t)
	m, _, disk = storedVM(t, f, open(), "sb")
	pass, held = new(atomic.Bool), make(chan struct{}, 64)
	free := make(chan struct{})
	bucket.mu.Lock()
	bucket.hold = func(key string) {
		if strings.Contains(key, "/packs/") && !pass.Load() {
			held <- struct{}{}
			<-free
		}
	}
	bucket.mu.Unlock()
	var once atomic.Bool
	release = func() {
		if !once.Swap(true) {
			pass.Store(true)
			close(free)
		}
	}
	t.Cleanup(release)
	return f, ctl, pagers, open, m, disk, pass, held, release
}

// With our Firecracker a sandbox runs before its disk is there. Until then nobody may
// copy that or leave the VM to another process.
func TestWakeRunsBeforeItsDisk(t *testing.T) {
	f, ctl, pagers, open, m, disk, pass, held, release := heldDisk(t, forkVersion)
	if _, err := f.Wake(t.Context(), Spec{ID: "sb", DiskMiB: 8, OwnSnapshot: true}, open(), m); err != nil {
		t.Fatal(err)
	}
	close((<-pagers).may)
	<-held
	table := f.layout("sb").hostPath("rootfs.ext4" + arrivingSuffix)
	pass.Store(true)
	guestWants(t, table, 5)
	eventually(t, "the piece that the guest waits for", func() bool {
		b, err := os.ReadFile(table)
		return err != nil || binary.NativeEndian.Uint32(b[4*6:]) == piecePresent
	})
	b, err := os.ReadFile(f.layout("sb").hostPath("rootfs.ext4"))
	if err != nil || !bytes.Equal(b[5<<20:6<<20], disk[5<<20:6<<20]) {
		t.Errorf("piece 5 is not there: %v", err)
	}
	if !f.MemoryPending("sb") {
		t.Fatal("the disk is there already")
	}
	ctl.takeCalls()
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	for what, err := range map[string]error{
		"snapshot": func() error { _, err := f.Snapshot(short, "sb", open(), "sandboxes/other/x/"); return err }(),
		"grow":     f.GrowDisk(short, "sb", 16),
		"copy":     func() error { _, err := f.StartFrom(short, "sb", Spec{ID: "copy", DiskMiB: 8}); return err }(),
	} {
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s of half a disk: %v", what, err)
		}
	}
	if calls := ctl.takeCalls(); len(calls) != 0 {
		t.Errorf("the VMM was asked %+v", calls)
	}
	release()
	if err := f.WaitMemory(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
	checkDisk(t, f, "sb", disk)
	if _, err := os.Lstat(table); err == nil {
		t.Error("the table is left")
	}
	if _, err := f.Snapshot(t.Context(), "sb", distant{diskStore(t), nil}, "x/"); err != nil {
		t.Error(err)
	}
}

// Where the VMM can't wait for a piece, or would keep its API waiting too, the guest
// waits for the disk as before.
func TestWakeWaitsForItsDisk(t *testing.T) {
	for name, c := range map[string]struct {
		version string
		old     bool // the drive of the snapshot has no thread
		eager   bool // the operator wants no sandbox to depend on the store
		table   bool
	}{
		"official":        {version: officialVersion},
		"an old snapshot": {version: forkVersion, old: true, table: true},
		"not wanted":      {version: forkVersion, eager: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctl, pagers, open, m, disk, _, held, release := heldDisk(t, c.version)
			ctl.oldDrives = c.old
			woke := make(chan error, 1)
			go func() {
				_, err := f.Wake(t.Context(), Spec{ID: "sb", DiskMiB: 8, OwnSnapshot: true}, open(func(s *snapshot.S3Config) { s.NoLazyMemory = c.eager }), m)
				woke <- err
			}()
			<-held
			select {
			case err := <-woke:
				t.Fatalf("it runs without its disk: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			if _, err := os.Lstat(f.layout("sb").hostPath("rootfs.ext4" + arrivingSuffix)); (err == nil) != c.table {
				t.Errorf("a table: %v, want one: %t", err, c.table)
			}
			release()
			if err := <-woke; err != nil {
				t.Fatal(err)
			}
			checkDisk(t, f, "sb", disk)
			if !c.eager {
				close((<-pagers).may)
			}
			if err := f.WaitMemory(t.Context(), "sb"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A guest whose disk can't be had is ended before it sees an error of the disk.
func TestDiskThatNeverComes(t *testing.T) {
	f, ctl, pagers, open, m, _, _, held, _ := heldDisk(t, forkVersion)
	if _, err := f.Wake(t.Context(), Spec{ID: "sb", DiskMiB: 8, OwnSnapshot: true}, open(), m); err != nil {
		t.Fatal(err)
	}
	close((<-pagers).may)
	<-held
	setState(t, f.layout("sb").hostPath("rootfs.ext4"+arrivingSuffix), 5, pieceFailed)
	eventually(t, "the end of the VMM", func() bool { v := ctl.vmmsCopy(); return v[len(v)-1].isDead() })
	if why, ended := f.Exited("sb"); !ended || !strings.Contains(why, "its disk could not be read") {
		t.Errorf("ended %t: %q", ended, why)
	}
	if err := f.WaitMemory(t.Context(), "sb"); err == nil {
		t.Error("nobody is told")
	}
	if err := f.Destroy(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
}

// A sandbox that goes while its disk is on its way leaves nothing behind, and
// neither does a wake that fails.
func TestDestroyWhileTheDiskArrives(t *testing.T) {
	f, ctl, pagers, open, m, _, _, held, release := heldDisk(t, forkVersion)
	spec := Spec{ID: "sb", DiskMiB: 8, OwnSnapshot: true}
	ctl.refuse = func(path string) bool { return path == "/snapshot/load" }
	if _, err := f.Wake(t.Context(), spec, open(), m); err == nil {
		t.Fatal("woke, though the VMM refused")
	}
	if _, err := os.Lstat(f.layout("sb").sandboxDir); err == nil {
		t.Error("the failed wake left its files")
	}
	ctl.refuse = nil
	for len(pagers) > 0 {
		<-pagers
	}
	if _, err := f.Wake(t.Context(), spec, open(), m); err != nil {
		t.Fatal(err)
	}
	<-held
	if err := f.Destroy(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(f.layout("sb").sandboxDir); err == nil {
		t.Error("its files are left")
	}
	if why, ended := f.Exited("sb"); ended {
		t.Errorf("it counts as lost: %q", why)
	}
	release()
}

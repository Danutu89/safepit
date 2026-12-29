package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"os/exec"
	goruntime "runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const pagedGuestSize = 16 * hugePage

// TestPagedGuestHelper is the VMM of the tests below, in a process of its own: a
// thread that waits for a page would stop the garbage collector of the process
// that has to bring it. It offers its memory on a socket as Firecracker does,
// and does what the lines on its stdin say.
func TestPagedGuestHelper(t *testing.T) {
	sock := os.Getenv("SAFEPIT_TEST_PAGED_GUEST")
	if sock == "" {
		t.Skip("helper process of TestPager*")
	}
	debug.SetGCPercent(-1)
	fail := func(err error) {
		if err != nil {
			fmt.Println("failed", err)
			os.Exit(1)
		}
	}
	fd, _, errno := unix.Syscall(unix.SYS_USERFAULTFD, unix.O_CLOEXEC|unix.O_NONBLOCK, 0, 0)
	if errno != 0 {
		fmt.Println("skip", errno)
		os.Exit(0)
	}
	// Two regions with a gap, the second not aligned to a huge page.
	const first = pagedGuestSize / 4
	var regions []uffdRegion
	area, err := unix.Mmap(-1, 0, 2*pagedGuestSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	fail(err)
	base := uint64(uintptr(unsafe.Pointer(&area[0])))
	regions = []uffdRegion{{Base: base, Size: first}, {Base: base + first + 5*4096, Size: pagedGuestSize - first, Offset: first}}
	at := func(off int64) []byte {
		if off < first {
			return area[off:first]
		}
		return area[off+5*4096:][:pagedGuestSize-off]
	}
	if off, err := strconv.ParseInt(os.Getenv("SAFEPIT_TEST_PAGED_FOREIGN"), 10, 64); err == nil {
		at(off)[0] = 0 // a page of zeros that nobody brought
	}
	fail(uffdAPI(int(fd)))
	for _, r := range regions {
		reg := struct{ start, len, mode, ioctls uint64 }{r.Base, r.Size, 1, 0}
		fail(uffdIoctl(int(fd), 0xc020aa00, unsafe.Pointer(&reg)))
	}
	msg, _ := json.Marshal(regions)
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	fail(err)
	_, _, err = c.WriteMsgUnix(msg, unix.UnixRights(int(fd)), nil)
	fail(err)
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var what string
		var off, n int64
		fmt.Sscan(in.Text(), &what, &off, &n)
		switch what {
		case "read": // the bytes, in hexadecimal
			fmt.Printf("%x\n", at(off)[:n])
		case "give": // back to the host
			fail(unix.Madvise(at(off)[:n], unix.MADV_DONTNEED))
			fmt.Println("given")
		case "write":
			at(off)[0] = byte(n)
			fmt.Println("written")
		case "all":
			for _, r := range [][2]int64{{0, first}, {first, pagedGuestSize - first}} {
				_, err := os.Stderr.Write(at(r[0])[:r[1]])
				fail(err)
			}
			os.Exit(0)
		}
	}
	os.Exit(0)
}

type pagedGuest struct {
	t    *testing.T
	cmd  *exec.Cmd
	in   io.Writer
	out  *bufio.Reader
	dump io.Reader
	ln   *net.UnixListener
}

func startPagedGuest(t *testing.T, env ...string) *pagedGuest {
	t.Helper()
	if !canPageMemory() {
		t.Skip("needs /dev/userfaultfd (root)")
	}
	ln, sock := memSocket(t)
	g := &pagedGuest{t: t, ln: ln, cmd: exec.Command(os.Args[0], "-test.run=^TestPagedGuestHelper$")}
	g.cmd.Env = append(append(os.Environ(), "SAFEPIT_TEST_PAGED_GUEST="+sock), env...)
	g.in, _ = g.cmd.StdinPipe()
	out, _ := g.cmd.StdoutPipe()
	g.dump, _ = g.cmd.StderrPipe()
	g.out = bufio.NewReader(out)
	if err := g.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.cmd.Process.Kill(); g.cmd.Wait() })
	return g
}

// do sends a line and returns the answer; it fails the test when the guest hangs.
func (g *pagedGuest) do(format string, args ...any) string {
	g.t.Helper()
	fmt.Fprintf(g.in, format+"\n", args...)
	got := make(chan string, 1)
	go func() {
		line, _ := g.out.ReadString('\n')
		got <- strings.TrimSpace(line)
	}()
	select {
	case line := <-got:
		return line
	case <-time.After(20 * time.Second):
		g.t.Fatalf("the guest waits for ever at %q", fmt.Sprintf(format, args...))
		return ""
	}
}

// slowMemory is a pagedMemory whose blocks come when the test lets them.
type slowMemory struct {
	data   []byte
	blocks []int64
	gate   chan struct{} // ReadAll goes on when it is closed

	mu    sync.Mutex
	fail  error
	reads []int64
}

const slowBlock = 256 << 10

func (m *slowMemory) Size() int64      { return int64(len(m.data)) }
func (m *slowMemory) BlockSize() int64 { return slowBlock }
func (m *slowMemory) Blocks() []int64  { return m.blocks }

func (m *slowMemory) Read(ctx context.Context, i int64, put func([]byte) error) error {
	m.mu.Lock()
	m.reads = append(m.reads, i)
	fail := m.fail
	m.mu.Unlock()
	if fail != nil {
		return fail
	}
	return put(m.data[i*slowBlock:][:slowBlock])
}

func (m *slowMemory) ReadAll(ctx context.Context, first []int64, have func(int64) bool, put func(int64, []byte) error) error {
	select {
	case <-m.gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(m.blocks))
	todo := make(chan int64, len(m.blocks))
	for _, i := range m.blocks {
		todo <- i
	}
	close(todo)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range todo {
				if have(i) {
					continue
				}
				if err := put(i, m.data[i*slowBlock:][:slowBlock]); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	return <-errs
}

func newSlowMemory() *slowMemory {
	m := &slowMemory{data: make([]byte, pagedGuestSize), gate: make(chan struct{})}
	rng := rand.New(rand.NewSource(1))
	for i := range int64(pagedGuestSize / slowBlock) {
		if i%5 == 4 {
			continue // no data
		}
		m.blocks = append(m.blocks, i)
		for p := i * slowBlock; p < (i+1)*slowBlock; p += 4096 {
			if rng.Intn(3) > 0 {
				rng.Read(m.data[p : p+4096])
			}
		}
	}
	return m
}

type pagerEnd struct {
	needed []int64
	err    error
}

func runPager(t *testing.T, g *pagedGuest, m *slowMemory) (end chan pagerEnd, cancel func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	p, err := startPager(ctx, g.ln, m, g.cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	end = make(chan pagerEnd, 1)
	go func() {
		needed, err := p.run(ctx, nil)
		end <- pagerEnd{needed, err}
	}()
	return end, cancel
}

func waitPager(t *testing.T, end chan pagerEnd) pagerEnd {
	t.Helper()
	select {
	case e := <-end:
		return e
	case <-time.After(20 * time.Second):
		t.Fatal("the pager does not end")
		return pagerEnd{}
	}
}

// A guest that runs before its memory is there reads what the file has, zeros
// where it gave memory back, and what it wrote; and in the end nothing waits.
func TestPager(t *testing.T) {
	g, m := startPagedGuest(t), newSlowMemory()
	end, cancel := runPager(t, g, m)
	defer cancel()
	want := bytes.Clone(m.data)
	hex := func(off, n int64) string { return fmt.Sprintf("%x", want[off:off+n]) }

	// Nothing was fetched ahead: each of these waits for its block.
	for _, off := range []int64{7*slowBlock + 100, 7*slowBlock + 9000, 0, 60 * slowBlock, 4*slowBlock + 5} {
		if got := g.do("read %d 64", off); got != hex(off, 64) {
			t.Fatalf("at %d: %s, want %s", off, got, hex(off, 64))
		}
	}
	m.mu.Lock()
	if fmt.Sprint(m.reads) != "[7 0 60]" {
		t.Errorf("fetched for the guest: %v", m.reads)
	}
	m.mu.Unlock()

	// Given back before it arrived, in the middle of a block, over a border of
	// blocks and after it arrived; and written after that.
	for _, r := range [][2]int64{{10*slowBlock + 8192, 5 * 4096}, {12*slowBlock - 4096, 8192}, {20 * slowBlock, slowBlock}, {7 * slowBlock, 8192}} {
		if got := g.do("give %d %d", r[0], r[1]); got != "given" {
			t.Fatal(got)
		}
		clear(want[r[0] : r[0]+r[1]])
	}
	for _, off := range []int64{10*slowBlock + 8192, 10*slowBlock + 4096, 12*slowBlock - 4096, 12 * slowBlock, 20*slowBlock + 4096, 7 * slowBlock, 7*slowBlock + 8192} {
		if got := g.do("read %d 64", off); got != hex(off, 64) {
			t.Fatalf("after giving memory back, at %d: %s, want %s", off, got, hex(off, 64))
		}
	}
	for _, off := range []int64{10*slowBlock + 3*4096, 30*slowBlock + 4096, 34 * slowBlock} {
		g.do("write %d 7", off)
		want[off] = 7
	}

	// The rest comes while the guest goes on giving memory back.
	close(m.gate)
	for i := int64(40); i < 60; i++ {
		off := i*slowBlock + 12288
		g.do("give %d 8192", off)
		clear(want[off : off+8192])
	}
	e := waitPager(t, end)
	if e.err != nil {
		t.Fatal(e.err)
	}
	if len(e.needed) < 5 || !slices.Equal(e.needed[:3], []int64{7, 0, 60}) {
		t.Errorf("needed first: %v", e.needed)
	}
	if got := g.do("give 0 4096"); got != "given" { // nobody answers for it now
		t.Fatal(got)
	}
	clear(want[:4096])
	fmt.Fprintln(g.in, "all")
	// Not to the end: a test built with -cover adds a warning there.
	got := make([]byte, len(want))
	if n, err := io.ReadFull(g.dump, got); err != nil {
		t.Fatalf("%d bytes, %v", n, err)
	}
	for off := 0; off < len(want); off += 4096 {
		if !bytes.Equal(got[off:off+4096], want[off:off+4096]) {
			t.Fatalf("the page at %#x (block %d) differs", off, off/slowBlock)
		}
	}
}

// Many pages given back and read again while everything arrives: no page may
// come back with what it had, and nobody may wait for ever.
func TestPagerRaces(t *testing.T) {
	for range 5 {
		g, m := startPagedGuest(t), newSlowMemory()
		end, cancel := runPager(t, g, m)
		want := bytes.Clone(m.data)
		rng := rand.New(rand.NewSource(time.Now().UnixNano()))
		close(m.gate)
		for range 300 {
			off := rng.Int63n(pagedGuestSize/4096) * 4096
			if rng.Intn(2) == 0 {
				g.do("give %d 4096", off)
				clear(want[off : off+4096])
			}
			if got := g.do("read %d 32", off); got != fmt.Sprintf("%x", want[off:off+32]) {
				t.Fatalf("at %#x: %s, want %x", off, got, want[off:off+32])
			}
		}
		if e := waitPager(t, end); e.err != nil {
			t.Fatal(e.err)
		}
		cancel()
	}
}

// Memory that can't be had, a VMM that ends and a sandbox that is destroyed all
// end the pager, and leave nothing open.
func TestPagerEnds(t *testing.T) {
	files := func() int {
		es, _ := os.ReadDir("/proc/self/fd")
		return len(es)
	}
	goruntime.GC()
	broken := errors.New("the store is gone")
	for name, tc := range map[string]struct {
		do   func(g *pagedGuest, m *slowMemory, cancel func())
		want error
	}{
		"store": {func(g *pagedGuest, m *slowMemory, _ func()) {
			m.mu.Lock()
			m.fail = broken
			m.mu.Unlock()
			fmt.Fprintln(g.in, "read 0 8")
		}, broken},
		"destroyed": {func(_ *pagedGuest, _ *slowMemory, cancel func()) { cancel() }, context.Canceled},
		"vmm": {func(g *pagedGuest, m *slowMemory, _ func()) {
			g.cmd.Process.Kill()
			g.cmd.Wait()
			close(m.gate)
		}, unix.ESRCH},
	} {
		t.Run(name, func(t *testing.T) {
			g, m := startPagedGuest(t), newSlowMemory()
			before := files()
			end, cancel := runPager(t, g, m)
			defer cancel()
			tc.do(g, m, cancel)
			if e := waitPager(t, end); !errors.Is(e.err, tc.want) {
				t.Errorf("got %v, want %v", e.err, tc.want)
			}
			if after := files(); after > before {
				t.Errorf("%d files open, %d before", after, before)
			}
		})
	}
}

// A page that is there before the node brought it, as seen on CI, is no copy of
// the guest's: unless it has the same bytes, the guest must not go on with it.
func TestPagerForeignPage(t *testing.T) {
	const off = 7*slowBlock + 3*4096
	// start has somebody else put a page there once the pager is ready.
	start := func(t *testing.T, page []byte) *uffdPager {
		g, m := startPagedGuest(t), newSlowMemory()
		copy(m.data[off:], "not zero")
		gp, err := startPager(t.Context(), g.ln, m, g.cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		p := gp.(*uffdPager)
		if page == nil {
			page = m.data[off:][:4096]
		}
		if err := uffdFill(p.fd, p.where(off, 4096)[0].addr, page); err != nil {
			t.Fatal(err)
		}
		close(m.gate)
		return p
	}
	run := func(t *testing.T, p *uffdPager) error {
		end := make(chan pagerEnd, 1)
		go func() {
			needed, err := p.run(t.Context(), nil)
			end <- pagerEnd{needed, err}
		}()
		return waitPager(t, end).err
	}
	t.Run("before the pager", func(t *testing.T) {
		g, m := startPagedGuest(t, fmt.Sprintf("SAFEPIT_TEST_PAGED_FOREIGN=%d", off)), newSlowMemory()
		if _, err := startPager(t.Context(), g.ln, m, g.cmd.Process.Pid); !errors.Is(err, errForeignPage) || errors.Is(err, errPager) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("zeros", func(t *testing.T) {
		p := start(t, make([]byte, 4096))
		if err := p.untouched(); !errors.Is(err, errForeignPage) {
			t.Errorf("before the guest runs: %v", err)
		}
		if err := run(t, p); !errors.Is(err, errForeignPage) {
			t.Errorf("the guest goes on with zeros: %v", err)
		}
	})
	t.Run("the same bytes", func(t *testing.T) {
		if err := run(t, start(t, nil)); err != nil {
			t.Error(err)
		}
	})
	t.Run("none", func(t *testing.T) {
		g, m := startPagedGuest(t), newSlowMemory()
		gp, err := startPager(t.Context(), g.ln, m, g.cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		p := gp.(*uffdPager)
		if err := p.untouched(); err != nil {
			t.Error(err)
		}
		// Nor are the blocks that the node did bring.
		if err := m.Read(t.Context(), 7, func(b []byte) error { return p.install(t.Context(), 7, b) }); err != nil {
			t.Fatal(err)
		}
		if err := p.untouched(); err != nil {
			t.Error(err)
		}
		close(m.gate)
		if err := run(t, p); err != nil {
			t.Error(err)
		}
	})
}

func TestPagerRefusesABadHandshake(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	m := newSlowMemory()
	good, _ := json.Marshal([]uffdRegion{{Base: hugePage, Size: pagedGuestSize}})
	for name, tc := range map[string]struct {
		msg  []byte
		fds  []int
		uffd bool // whether it says that userfaultfd does not work here
	}{
		"no fd":       {good, nil, false},
		"wrong size":  {[]byte(`[{"base_host_virt_addr":4096,"size":4096,"offset":0}]`), []int{int(null.Fd())}, false},
		"not an uffd": {good, []int{int(null.Fd())}, true},
	} {
		ln, sock := memSocket(t)
		go offer(t, sock, tc.msg, tc.fds...)
		if _, err := startPager(t.Context(), ln, m, os.Getpid()); err == nil || errors.Is(err, errPager) != tc.uffd {
			t.Errorf("%s: %v", name, err)
		}
	}
	ln, _ := memSocket(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := startPager(ctx, ln, m, os.Getpid()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a VMM that never comes: %v", err)
	}
}

//go:build go1.25 && unix

package guest

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// clockLogs is an agent whose logs belong to no process. In a bubble its loop
// runs on the clock of the test, which can count every look.
type clockLogs struct {
	t    *testing.T
	s    *Server
	logs []*bgLog

	armed atomic.Bool // by the agent, until the next write
	deaf  bool        // says it is armed, and never tells
	full  atomic.Bool // can't be armed
	arms  atomic.Int64
	inArm func() // before the watch is there
}

func newClockLogs(t *testing.T, watch bool, mods ...func(*clockLogs)) *clockLogs {
	s, err := New(Config{Root: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.logLimits = logLimits{size: 1 << 20, keep: 1 << 19, finished: 16, grace: time.Minute}
	x := &clockLogs{t: t, s: s}
	s.newLogWatch = func(func()) logWatch {
		if !watch {
			return nil
		}
		return x
	}
	t.Cleanup(func() { s.Close(); synctest.Wait() })
	for _, mod := range mods {
		mod(x)
	}
	x.start()
	return x
}

func (x *clockLogs) arm(*os.File) bool {
	if x.arms.Add(1); x.inArm != nil {
		x.inArm()
	}
	x.armed.Store(!x.full.Load())
	return !x.full.Load()
}

func (x *clockLogs) close() {}

func (x *clockLogs) start() *bgLog {
	path := filepath.Join(x.s.cfg.StateDir, fmt.Sprintf("proc-%d.log", len(x.logs)))
	f, err := os.Create(path)
	if err != nil {
		x.t.Fatal(err)
	}
	l := &bgLog{p: &bgProc{cmdGroup: cmdGroup{running: true}}, f: f, path: path}
	x.logs = append(x.logs, l)
	x.s.watchLog(l)
	return l
}

func (x *clockLogs) write(l *bgLog, n int) {
	size := x.size(l)
	if err := os.Truncate(l.path, size+int64(n)); err != nil {
		x.t.Fatal(err)
	}
	if _, err := l.f.WriteAt(make([]byte, n), size); err != nil {
		x.t.Fatal(err)
	}
	if !x.deaf && x.armed.Swap(false) {
		x.s.wakeLogs()
	}
}

func (x *clockLogs) size(l *bgLog) int64 {
	fi, err := l.f.Stat()
	if err != nil {
		x.t.Fatal(err)
	}
	return fi.Size()
}

func (x *clockLogs) looks() int {
	synctest.Wait()
	x.s.checkingLogs.Lock()
	defer x.s.checkingLogs.Unlock()
	return x.s.logChecks
}

// checks lets d pass and returns how many looks at the logs there were in it.
func (x *clockLogs) checks(d time.Duration) int {
	before := x.looks()
	time.Sleep(d)
	return x.looks() - before
}

func TestLooksAtAQuietLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newClockLogs(t, true)
		if n := x.checks(2 * time.Second); n > 6 {
			t.Errorf("%d looks in the first 2 s, want at most 6", n)
		}
		if n := x.checks(10 * time.Minute); n > 60 {
			t.Errorf("%d looks in 10 minutes in which nothing was written, want at most 60", n)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		x := newClockLogs(t, false)
		x.checks(2 * time.Second)
		if n := x.checks(time.Minute); n != 240 {
			t.Errorf("%d looks a minute where nothing tells about a write, want 240", n)
		}
	})
}

// However often a process writes, the watch must not cost looks.
func TestLooksAtALogThatIsWrittenSteadily(t *testing.T) {
	count := func(watch bool, every time.Duration) (n int, arms int64) {
		synctest.Test(t, func(t *testing.T) {
			x := newClockLogs(t, watch)
			for at := time.Now(); time.Since(at) < time.Minute; {
				n += x.checks(every)
				x.write(x.logs[0], 10)
			}
			arms = x.arms.Load()
		})
		return n, arms
	}
	for _, every := range []time.Duration{20 * time.Millisecond, 240 * time.Millisecond, 260 * time.Millisecond, 700 * time.Millisecond,
		990 * time.Millisecond, 1100 * time.Millisecond, 1300 * time.Millisecond, 2 * time.Second, 5 * time.Second, 9 * time.Second} {
		without, _ := count(false, every)
		with, arms := count(true, every)
		if with > without || arms > 60 {
			t.Errorf("a line every %v: %d looks a minute and %d watches, %d looks without them", every, with, arms, without)
		}
	}
}

// What a quiet log can grow until the next look is no more than without a watch.
func TestAQuietLogThatGrowsIsCut(t *testing.T) {
	const within = 250 * time.Millisecond
	cut := func(t *testing.T, x *clockLogs, l *bgLog, within time.Duration) {
		t.Helper()
		time.Sleep(within)
		synctest.Wait()
		if n := x.size(l); n > x.s.logLimits.size {
			t.Errorf("the log still has %d bytes after %v", n, within)
		}
	}
	for name, wait := range map[string]time.Duration{"right after the watch": 1101 * time.Millisecond, "later": 7 * time.Second} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newClockLogs(t, true)
				time.Sleep(wait)
				synctest.Wait()
				if !x.armed.Load() {
					t.Fatal("no watch")
				}
				x.write(x.logs[0], 2<<20)
				cut(t, x, x.logs[0], within)
			})
		})
	}
	t.Run("between the look and the watch", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var wrote atomic.Bool
			x := newClockLogs(t, true, func(x *clockLogs) {
				x.inArm = func() {
					if !wrote.Swap(true) {
						x.write(x.logs[0], 2<<20)
					}
				}
			})
			for at := time.Now(); !wrote.Load(); synctest.Wait() {
				if time.Sleep(time.Millisecond); time.Since(at) > 5*time.Second {
					t.Fatal("no watch")
				}
			}
			cut(t, x, x.logs[0], within)
		})
	})
	t.Run("of a new process", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			x := newClockLogs(t, true)
			time.Sleep(5 * time.Second)
			l := x.start()
			x.write(l, 2<<20)
			cut(t, x, l, within)
		})
	})
	t.Run("a watch that never tells", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			x := newClockLogs(t, true, func(x *clockLogs) { x.deaf = true })
			time.Sleep(5 * time.Second)
			x.write(x.logs[0], 2<<20)
			cut(t, x, x.logs[0], logCheckIdle)
		})
	})
}

func TestLooksWhenNoMoreCanBeWatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newClockLogs(t, true)
		x.full.Store(true)
		x.checks(2 * time.Second)
		if n := x.checks(time.Minute); n != 240 || x.arms.Load() > 7 {
			t.Errorf("%d looks a minute and %d tries to watch, want 240 and at most 7", n, x.arms.Load())
		}
		x.full.Store(false)
		x.checks(11 * time.Second)
		if n := x.checks(time.Minute); n > 6 {
			t.Errorf("%d looks a minute once there are watches again, want at most 6", n)
		}
	})
}

// The end of a process counts at once: its log may be one too many.
func TestALookWhenAProcessEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := newClockLogs(t, true)
		x.start()
		x.checks(5 * time.Second)
		p := x.logs[0].p
		p.mu.Lock()
		p.running, p.gone, p.endedAt = false, true, time.Now()
		p.mu.Unlock()
		x.s.wakeLogs()
		if n := x.checks(logCheckFast); n != 1 {
			t.Errorf("%d looks right after the end of a process, want 1", n)
		}
	})
}

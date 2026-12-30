package guest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func (x *logFixture) checks() int {
	x.s.checkingLogs.Lock()
	defer x.s.checkingLogs.Unlock()
	return x.s.logChecks
}

// untilQuiet waits until nobody has looked at the logs for 2 s.
func (x *logFixture) untilQuiet() {
	x.t.Helper()
	n, at := x.checks(), time.Now()
	x.until("the agent leaves quiet logs alone", func() bool {
		if now := x.checks(); now != n {
			n, at = now, time.Now()
		}
		return time.Since(at) > 2*time.Second
	})
}

func TestAQuietJobIsLeftAloneUntilItWrites(t *testing.T) {
	x := newLogFixture(t, logLimits{size: 256 << 10, keep: 128 << 10, finished: 16, grace: time.Minute})
	write := filepath.Join(t.TempDir(), "write")
	x.start("exec sleep 60")
	pid := x.start(fmt.Sprintf(`while [ ! -e %s ]; do sleep 0.05; done; seq 1000000; exec sleep 60`, write))
	x.untilQuiet()
	if err := os.WriteFile(write, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	x.until("the log is written", func() bool {
		fi, err := os.Stat(x.path(pid))
		return err == nil && fi.Size() > 0
	})
	x.until("the log is cut", func() bool {
		b, err := os.ReadFile(x.path(pid))
		return err == nil && len(b) < 256<<10 && len(b) > len(droppedMark) && string(b[len(b)-8:]) == "1000000\n"
	})
	if d := time.Since(at); d > logCheckIdle/2 {
		t.Errorf("a quiet job that writes 7 MB was noticed after %v", d)
	}
	x.untilQuiet() // and again
}

// A job that ends may have a log too many, or be the last one to look after.
func TestTheEndOfAQuietJobIsNoticed(t *testing.T) {
	x := newLogFixture(t, roomyLogs)
	end := filepath.Join(t.TempDir(), "end")
	pid := x.start(fmt.Sprintf(`while [ ! -e %s ]; do sleep 0.05; done`, end))
	x.untilQuiet()
	n := x.checks()
	if err := os.WriteFile(end, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x.until("the job ends", func() bool { return !x.running(pid) })
	at := time.Now()
	x.until("a look", func() bool { return x.checks() > n })
	if d := time.Since(at); d > logCheckIdle/2 {
		t.Errorf("the end of a quiet job was noticed after %v", d)
	}
}

// Without inotify, or with none left, the timer looks as often as it must.
func TestAQuietJobWithoutInotify(t *testing.T) {
	x := newLogFixture(t, roomyLogs)
	x.s.newLogWatch = func(func()) logWatch { return nil }
	x.start("exec sleep 60")
	at := time.Now()
	x.until("20 looks", func() bool { return x.checks() >= 20 })
	if d := time.Since(at); d < 4*time.Second {
		t.Errorf("20 looks in %v, want about 5 s", d)
	}
}

func TestLogWatch(t *testing.T) {
	woken := make(chan struct{}, 100)
	told := func(what string, want bool) {
		t.Helper()
		wait := 200 * time.Millisecond
		if want {
			wait = 10 * time.Second
		}
		select {
		case <-woken:
			if !want {
				t.Errorf("%s: told", what)
			}
		case <-time.After(wait):
			if want {
				t.Errorf("%s: not told", what)
			}
		}
		for time.Sleep(20 * time.Millisecond); len(woken) > 0; {
			<-woken // that the watch is over
		}
	}
	w := newLogWatch(func() { woken <- struct{}{} })
	if w == nil {
		t.Skip("no inotify here")
	}
	path := filepath.Join(t.TempDir(), "log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	job, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer job.Close()
	arm := func() {
		t.Helper()
		if !w.arm(f) {
			t.Fatal("can't watch the log")
		}
	}

	job.WriteString("x")
	told("no watch yet", false)
	arm()
	told("nothing written", false)
	arm()
	job.WriteString("x")
	told("written", true)
	job.WriteString("x")
	told("written again without a new watch", false)
	arm()
	job.Truncate(0)
	told("cut", true)

	// Another file at the path is not the log.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	other, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	arm()
	for time.Sleep(20 * time.Millisecond); len(woken) > 0; {
		<-woken
	}
	other.WriteString("x")
	told("another file at its path written", false)
	job.WriteString("x")
	told("written after its name is gone", true)

	arm()
	w.close()
	told("closed", true)
	if w.arm(f) {
		t.Error("a closed watch can be armed")
	}
	if g, err := os.Create(path); err != nil {
		t.Fatal(err)
	} else if g.Close(); w.arm(g) {
		t.Error("a closed log can be watched")
	}
}

// The agent's own loop closes what it opened.
func TestLogWatchIsClosed(t *testing.T) {
	inotify := func() (n int) {
		fds, _ := os.ReadDir("/proc/self/fd")
		for _, fd := range fds {
			if to, _ := os.Readlink("/proc/self/fd/" + fd.Name()); to == "anon_inode:inotify" {
				n++
			}
		}
		return n
	}
	before := inotify()
	x := newLogFixture(t, roomyLogs)
	for range 20 {
		x.start("exec sleep 60")
	}
	x.untilQuiet()
	if n := inotify() - before; n != 1 {
		t.Errorf("%d inotify instances for 20 logs, want 1", n)
	}
	x.s.Close()
	x.until("the inotify instance is closed", func() bool { return inotify() == before })
}

func TestOpenElsewhere(t *testing.T) {
	var files []*os.File
	for i := range 5 {
		f, err := os.Create(filepath.Join(t.TempDir(), "log"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		files = append(files, f)
		if i%2 == 0 {
			continue
		}
		c := exec.Command("sleep", "60")
		c.Stdout = f
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		defer c.Wait()
		defer c.Process.Kill()
	}
	open := openElsewhere(files)
	for i, f := range files {
		if open[f] != (i%2 == 1) {
			t.Errorf("file %d open in another process: %v", i, open[f])
		}
	}
	if len(openElsewhere(nil)) > 0 {
		t.Error("something of nothing is open")
	}
}

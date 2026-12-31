package runtime

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"
	"time"
)

// The calls of a sandbox's whole life go over one connection, and it goes with
// the sandbox: closed, not only forgotten.
func TestFirecrackerKeepsOneAPIConnection(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	for _, id := range []string{"a", "b"} {
		if _, err := f.Create(t.Context(), Spec{ID: id, DiskMiB: 1}); err != nil {
			t.Fatal(err)
		}
	}
	vmms := ctl.vmmsCopy()
	started := vmms[0].apiConns.Load()
	for range 5 {
		if err := errors.Join(f.Pause(t.Context(), "a"), f.Resume(t.Context(), "a")); err != nil {
			t.Fatal(err)
		}
	}
	if n := vmms[0].apiConns.Load() - started; n != 0 {
		t.Errorf("five pauses and resumes opened %d connections", n)
	}
	if a, b := vmms[0].peers(), vmms[1].peers(); a != 1 || b != 1 {
		t.Fatalf("%d and %d connections are open, want one for each VMM", a, b)
	}
	in, err := f.get("a")
	if err != nil {
		t.Fatal(err)
	}
	// The VMM stays, as for the node that adopts it: the connection must not.
	f.Release("a")
	waitFor(t, "the connection of a sandbox that was let go to close", func() bool { return vmms[0].peers() == 0 })
	if n := vmms[1].peers(); n != 1 {
		t.Errorf("the other sandbox has %d connections", n)
	}
	// Whoever still has the client can use it.
	if err := in.api.patch(t.Context(), "/vm", fcVMState{State: "Paused"}); err != nil {
		t.Error(err)
	}
	in.api.close()
	vmms[0].Kill()
	if err := f.Destroy(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the connection of a destroyed sandbox to close", func() bool { return vmms[1].peers() == 0 })
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited 10 s for %s", what)
		}
	}
}

func TestPoll(t *testing.T) {
	var got []time.Duration
	for p := newPoll(2 * time.Millisecond); len(got) < 6; {
		got = append(got, p.next()/time.Microsecond)
	}
	if want := []time.Duration{200, 400, 800, 1600, 2000, 2000}; !slices.Equal(got, want) {
		t.Errorf("pauses of %d µs, want %d", got, want)
	}
	if d := newPoll(50 * time.Microsecond).next(); d != 50*time.Microsecond {
		t.Errorf("a first pause of %v, over the longest", d)
	}
}

// A guest that never answers is not asked without a pause.
func TestWaitHealthyBacksOff(t *testing.T) {
	asked := 0
	err := waitHealthy(t.Context(), 100*time.Millisecond, 10*time.Millisecond, func(context.Context) (net.Conn, error) {
		asked++
		return nil, errors.New("nobody there")
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if asked < 2 || asked > 20 { // at most 6 in the first 12.6 ms, then one in 10 ms
		t.Errorf("asked %d times in 100 ms", asked)
	}
}

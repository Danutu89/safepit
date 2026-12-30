package node

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gateApp stands for the app: a request ends when it is told to, or by itself
// after takes. One at a time when it is slow like a server with one thread.
type gateApp struct {
	takes    time.Duration
	oneByOne sync.Mutex
	serial   bool
	in, most atomic.Int64
	arrived  atomic.Int64
	answer   chan struct{} // for requests to /poll
}

func (a *gateApp) get(path string) {
	a.arrived.Add(1)
	n := a.in.Add(1)
	defer a.in.Add(-1)
	for m := a.most.Load(); n > m && !a.most.CompareAndSwap(m, n); m = a.most.Load() {
	}
	if path == "/poll" {
		<-a.answer
		return
	}
	if a.serial {
		a.oneByOne.Lock()
		defer a.oneByOne.Unlock()
	}
	time.Sleep(a.takes)
}

func (g *pageGate) send(app *gateApp, key, path string, n int) *sync.WaitGroup {
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			began, err := g.enter(context.Background(), key)
			if err != nil {
				return
			}
			app.get(path)
			began()
			began() // as after an answer that the proxy ends too
		}()
	}
	return &wg
}

func arrives(t *testing.T, app *gateApp, n int64) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); app.arrived.Load() < n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d requests reached the app, want %d", app.arrived.Load(), n)
		}
	}
}

func (g *pageGate) empty(t *testing.T) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.open) != 0 {
		t.Errorf("%d pages left behind", len(g.open))
	}
}

func TestPageGateGivesAnAppAFewAtATime(t *testing.T) {
	g := &pageGate{wait: time.Minute}
	app := &gateApp{takes: time.Millisecond}
	g.send(app, "a", "/", 200).Wait()
	if n, m := app.arrived.Load(), app.most.Load(); n != 200 || m != pageRequests {
		t.Errorf("%d requests, %d at once; want 200 and %d", n, m, pageRequests)
	}
	g.empty(t)
}

// A slow app that goes on answering is not taken for one with long polls, or it
// would get all at once after all.
func TestPageGateHoldsForASlowApp(t *testing.T) {
	g := &pageGate{wait: 500 * time.Millisecond}
	app := &gateApp{takes: 20 * time.Millisecond, serial: true}
	g.send(app, "a", "/", 60).Wait() // more than twice wait, and each much less
	if m := app.most.Load(); m != pageRequests {
		t.Errorf("%d at once, want %d", m, pageRequests)
	}
	g.empty(t)
}

// Long polls keep nobody waiting for longer than wait, and only once.
func TestPageGateLetsPastLongPolls(t *testing.T) {
	const wait = time.Second
	g := &pageGate{wait: wait}
	app := &gateApp{answer: make(chan struct{})}
	start := time.Now()
	polls := g.send(app, "a", "/poll", 100)
	arrives(t, app, pageRequests)
	g.send(app, "b", "/", 20).Wait() // another browser
	if took := time.Since(start); took > wait {
		t.Errorf("another browser waited %v for the polls", took)
	}
	arrives(t, app, 120)
	if took := time.Since(start); took < wait || took > 10*wait {
		t.Errorf("the polls went on after %v, want about %v", took, wait)
	}
	start = time.Now()
	g.send(app, "a", "/", 50).Wait()
	if took := time.Since(start); took > wait {
		t.Errorf("a request beside the polls took %v", took)
	}
	close(app.answer)
	polls.Wait()
	g.empty(t)
}

// Six polls and then a pause: the next request finds out at once.
func TestPageGateDoesNotWaitTwice(t *testing.T) {
	const wait = time.Second
	g := &pageGate{wait: wait}
	app := &gateApp{answer: make(chan struct{})}
	polls := g.send(app, "a", "/poll", pageRequests)
	arrives(t, app, pageRequests)
	time.Sleep(wait)
	start := time.Now()
	g.send(app, "a", "/", 1).Wait()
	if took := time.Since(start); took > wait/2 {
		t.Errorf("waited %v more", took)
	}
	close(app.answer)
	polls.Wait()
	g.empty(t)
}

// Who leaves while it waits takes nothing along.
func TestPageGateForgetsWhoLeft(t *testing.T) {
	g := &pageGate{wait: time.Minute}
	app := &gateApp{answer: make(chan struct{})}
	polls := g.send(app, "a", "/poll", pageRequests)
	arrives(t, app, pageRequests)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(10*time.Millisecond, cancel)
	if _, err := g.enter(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	close(app.answer)
	polls.Wait()
	g.empty(t)
	g.send(app, "a", "/", 20).Wait()
	if n := app.arrived.Load(); n != pageRequests+20 {
		t.Errorf("%d requests reached the app", n)
	}
}

package node

import (
	"context"
	"sync"
	"time"
)

// pageRequests is how many requests of one browser an app gets before it has
// begun to answer them: what a browser allows itself over HTTP/1.1.
const pageRequests = 6

// pageGate holds back the requests of a page that came over HTTP/2. A browser
// sends a hundred of them at once then, and a small server loses connections:
// Python's http.server has a queue of 5. Each browser has places of its own, for
// each app, so nobody waits for the visitors of others.
//
// Only a request whose answer has not begun takes a place, so streams hold
// nobody up. An app that begins no answer for as long as wait is busy with long
// polls: then all who wait go on, and who comes later finds the places free.
type pageGate struct {
	wait time.Duration
	mu   sync.Mutex
	open map[string]*page // while it has requests
}

type page struct {
	// under pageGate.mu
	requests int
	moved    time.Time // when a request last took a place, or was answered
	*pageRound
}

// pageRound is the places until the app answers nothing for too long.
type pageRound struct {
	places chan struct{}
	over   chan struct{}
}

func newPageRound() *pageRound {
	return &pageRound{places: make(chan struct{}, pageRequests), over: make(chan struct{})}
}

// enter returns when a request may go to the app; key names the browser and the
// app. began is for when the answer begins, or there is none; only the first call
// counts.
func (g *pageGate) enter(ctx context.Context, key string) (began func(), err error) {
	g.mu.Lock()
	p := g.open[key]
	if p == nil {
		p = &page{pageRound: newPageRound()}
		if g.open == nil {
			g.open = map[string]*page{}
		}
		g.open[key] = p
	}
	p.requests++
	round := p.pageRound
	g.mu.Unlock()

	place, err := g.take(ctx, p, round)
	leave := func() {
		if place {
			<-round.places
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if err == nil {
			p.moved = time.Now()
		}
		if p.requests--; p.requests == 0 {
			delete(g.open, key)
		}
	}
	if err != nil {
		leave()
		return nil, err
	}
	return sync.OnceFunc(leave), nil
}

// take waits for a place, or for the end of the round.
func (g *pageGate) take(ctx context.Context, p *page, round *pageRound) (place bool, err error) {
	for {
		left := g.wait
		g.mu.Lock()
		if len(round.places) == pageRequests {
			left -= time.Since(p.moved)
		}
		if left <= 0 && p.pageRound == round {
			close(round.over)
			p.pageRound = newPageRound()
		}
		g.mu.Unlock()
		t := time.NewTimer(left)
		select {
		case round.places <- struct{}{}:
			t.Stop()
			g.mu.Lock()
			p.moved = time.Now()
			g.mu.Unlock()
			return true, nil
		case <-round.over:
			t.Stop()
			return false, nil
		case <-ctx.Done():
			t.Stop()
			return false, ctx.Err()
		case <-t.C: // did the app answer something in the meantime?
		}
	}
}

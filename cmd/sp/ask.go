package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/client"
)

// How long a command that asks again and again bears with a server that says
// nothing; shorter in tests. TCP alone gives up a request that nobody took after
// a quarter of an hour.
var (
	// askQuiet without a byte: it asks whether the server is there.
	askQuiet = 30 * time.Second
	// askAgain without a byte from a server that is there: the request may be
	// lost, with its connection, so it goes out once more on another one.
	askAgain = time.Minute
	// askGone without a byte from the server at all: it is gone. A terminal
	// ends after about as long.
	askGone = 2 * time.Minute
)

// errGone is a server that stopped answering.
type errGone struct{ after time.Duration }

func (e errGone) Error() string { return fmt.Sprintf("nothing came from it for %s", e.after) }

// asker sends the requests of a command that asks again and again, where a
// server that is gone must not look like one that has nothing new. They must be
// ones that can be sent twice.
type asker struct {
	c   *client.Client
	now *line // for the next request
}

func newAsker(c *client.Client) *asker { return &asker{c: c, now: newLine(c)} }

// clock is when something came from the server, as the time since began. (With
// that, unlike with the time of day, a machine that slept has not waited.)
type clock struct{ at atomic.Int64 }

var began = time.Now()

func (c *clock) hear() { c.at.Store(int64(time.Since(began))) }

// since is how long nothing came, counted from start at the earliest.
func (c *clock) since(start time.Time) time.Duration {
	return min(time.Since(start), time.Since(began)-time.Duration(c.at.Load()))
}

// line is a client with connections of its own, and when something came on them.
type line struct {
	c *client.Client
	clock
}

func newLine(c *client.Client) *line {
	l := &line{}
	l.c = c.Apart(l.hear)
	return l
}

// ask returns what call does. An answer may take long, since a sandbox may have
// to wake for it, and nothing is cut while the server is there: a wake that is
// cut starts over.
func ask[T any](ctx context.Context, a *asker, call func(context.Context, *client.Client) (T, error)) (T, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		v   T
		err error
		on  *line
	}
	got := make(chan answer, 2) // nobody waits for the one that comes last
	send := func(l *line) {
		go func() {
			v, err := call(ctx, l.c)
			got <- answer{v, err, l}
		}()
	}
	start, first := time.Now(), a.now
	var second *line
	var server clock // of the questions whether it is there
	probing, probed := false, make(chan struct{}, 1)
	send(first)
	tick := time.NewTicker(askQuiet / 6)
	defer tick.Stop()
	for {
		select {
		case r := <-got:
			var ae *client.APIError
			if r.on == second && r.err != nil && !errors.As(r.err, &ae) {
				continue // it was only an attempt
			}
			a.now = r.on
			return r.v, r.err
		case <-probed:
			probing = false
		case <-tick.C:
		}
		quiet := first.since(start)
		if second != nil {
			quiet = min(quiet, second.since(start))
		}
		silence := min(quiet, server.since(start))
		if silence >= askGone {
			var none T
			return none, errGone{askGone}
		}
		if silence >= askQuiet && !probing {
			probing = true
			go func() {
				ctx, cancel := context.WithTimeout(ctx, askQuiet/3)
				defer cancel()
				_ = a.c.Apart(server.hear).Health(ctx) // what counts is that something comes
				probed <- struct{}{}
			}()
		}
		if second == nil && quiet >= askAgain && silence < askQuiet {
			second = newLine(a.c)
			send(second)
		}
	}
}

// soon is for a question that no sandbox has to wake for, from a command that
// bears with a few that fail: each ends after askQuiet.
func soon[T any](ctx context.Context, call func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, askQuiet)
	defer cancel()
	v, err := call(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		err = errGone{askQuiet}
	}
	return v, err
}

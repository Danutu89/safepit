package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/client"
)

const (
	// cpMaxBytes is how much of the files being sent is in memory at once: as
	// much as one file may have.
	cpMaxBytes = client.MaxFileSize
	// cpRateWait is the longest that a copy waits for the server's rate limit.
	// The client itself gives up sooner; but side by side a copy uses up in
	// seconds what one file after the other had minutes for.
	cpRateWait = 5 * time.Minute
)

// cpSleep waits for a rate limit; tests replace it.
var cpSleep = func(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// cpRequests are the requests of one copy, several at a time.
type cpRequests struct {
	ctx    context.Context // ends with the first error, which is its cause
	cancel context.CancelCauseFunc

	mu       sync.Mutex
	changed  *sync.Cond
	limit    int
	underway int
	bytes    int64

	// alone is held shared by each request, and wholly by one that goes alone.
	alone sync.RWMutex
}

func newCpRequests(ctx context.Context, c *client.Client) *cpRequests {
	r := &cpRequests{limit: c.Parallel()}
	r.ctx, r.cancel = context.WithCancelCause(ctx)
	r.changed = sync.NewCond(&r.mu)
	return r
}

// take waits until a request with a file of size bytes may start; give ends it.
// After an error those under way end soon, so it doesn't look at ctx.
func (r *cpRequests) take(size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.underway > 0 && (r.underway >= r.limit || r.bytes+size > cpMaxBytes) {
		r.changed.Wait()
	}
	r.underway++
	r.bytes += size
}

func (r *cpRequests) give(size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.underway--
	r.bytes -= size
	r.changed.Broadcast()
}

// stop ends the copy with err, unless it is nil or another one came first.
func (r *cpRequests) stop(err error) {
	if err != nil {
		r.cancel(err)
	}
}

// wait returns the first error, once nothing is under way.
func (r *cpRequests) wait() error {
	r.mu.Lock()
	for r.underway > 0 {
		r.changed.Wait()
	}
	r.mu.Unlock()
	err := context.Cause(r.ctx)
	r.cancel(nil)
	return err
}

// request does f, which is a request. One that the server's rate limit refuses,
// after the retries of the client, is done again with no other beside it.
func (r *cpRequests) request(f func(context.Context) error) error {
	r.alone.RLock()
	err := r.ctx.Err()
	if err == nil {
		err = f(r.ctx)
	}
	r.alone.RUnlock()
	if _, limited := rateLimited(err); !limited {
		return err
	}
	r.alone.Lock()
	defer r.alone.Unlock()
	if r.ctx.Err() != nil {
		return err
	}
	err = f(r.ctx)
	if wait, limited := rateLimited(err); limited && wait > 0 && wait <= cpRateWait {
		fmt.Fprintf(cliErr, "sp: the server's rate limit is reached; going on in %s\n", wait)
		if cpSleep(r.ctx, wait) == nil {
			err = f(r.ctx)
		}
	}
	return err
}

func rateLimited(err error) (retryAfter time.Duration, limited bool) {
	var ae *client.APIError
	if errors.As(err, &ae) && ae.StatusCode == http.StatusTooManyRequests {
		return ae.RetryAfter, true
	}
	return 0, false
}

// stoppable does f, and ends its context when a signal ends the program, so that
// it can first remove its temporary files.
func stoppable(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sigs := make(chan os.Signal, 1)
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) { // nohup
			signal.Notify(sigs, s)
		}
	}
	defer signal.Stop(sigs)
	done := make(chan error, 1)
	go func() { done <- f(ctx) }()
	select {
	case err := <-done:
		return err
	case s := <-sigs:
		signal.Stop(sigs) // the next one doesn't wait
		cancel()
		<-done
		// Whoever started the program sees that a signal ended it.
		_ = syscall.Kill(os.Getpid(), s.(syscall.Signal))
		time.Sleep(time.Second) // it comes to another thread
		return errors.New("interrupted")
	}
}

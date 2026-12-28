package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

var errStalled = errors.New("snapshot/s3: no answer from the endpoint")

// stallWatch cancels a request that makes no progress for a while. A blob
// can take long to transfer, so there is no limit on the whole request.
type stallWatch struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	after  time.Duration
	timer  *time.Timer
}

func newStallWatch(ctx context.Context, after time.Duration) (context.Context, *stallWatch) {
	ctx, cancel := context.WithCancelCause(ctx)
	w := &stallWatch{ctx: ctx, cancel: cancel, after: after}
	w.timer = time.AfterFunc(after, func() {
		cancel(fmt.Errorf("%w for %s", errStalled, after))
	})
	return ctx, w
}

func (w *stallWatch) progress() { w.timer.Reset(w.after) }
func (w *stallWatch) pause()    { w.timer.Stop() }
func (w *stallWatch) close()    { w.timer.Stop(); w.cancel(nil) }

// explain replaces the "context canceled" of a stalled request.
func (w *stallWatch) explain(err error) error {
	if cause := context.Cause(w.ctx); errors.Is(cause, errStalled) {
		return cause
	}
	return err
}

// progressReader is a request body: reading it means data is being sent.
type progressReader struct {
	r     io.Reader
	watch *stallWatch
}

func (p *progressReader) Read(b []byte) (int, error) {
	p.watch.progress()
	return p.r.Read(b)
}

// watchedBody is a response body. The time the caller takes between two
// reads does not count.
type watchedBody struct {
	rc    io.ReadCloser
	watch *stallWatch
	// partial: it has only the range that was asked for.
	partial bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	b.watch.progress()
	n, err := b.rc.Read(p)
	b.watch.pause()
	if err != nil && err != io.EOF {
		err = b.watch.explain(err)
	}
	return n, err
}

func (b *watchedBody) Close() error {
	b.watch.close()
	return b.rc.Close()
}

package gateway

import (
	"context"
	"errors"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A write about something that is already so (a sandbox that runs, a request
// that is over) can find the database failing over. The request does not wait
// for the end of that. The write goes on without it.

const (
	laterFirst = 500 * time.Millisecond // before the first try, and twice as long before each next one
	laterMost  = 5 * time.Second
)

// later tries write in the background until the store takes it: nil and
// ErrNotFound end it. write may have been done by an earlier try whose answer
// got lost, so it must be one that can be done twice. After createTimeout, or
// when the process ends, it is up to the reaper.
func (s *Server) later(what, id string, write func(ctx context.Context) error) {
	go func() {
		over := time.Now().Add(createTimeout)
		for pause := laterFirst; ; pause = min(2*pause, laterMost) {
			select {
			case <-s.baseCtx.Done():
				s.log.Error("not stored before the stop: "+what, "id", id)
				return
			case <-time.After(pause):
			}
			ctx, cancel := context.WithTimeout(s.baseCtx, discardTimeout)
			err := write(ctx)
			cancel()
			if err == nil || errors.Is(err, store.ErrNotFound) {
				s.log.InfoContext(ctx, "stored after all: "+what, "id", id)
				return
			}
			if time.Now().After(over) {
				s.log.ErrorContext(ctx, "not stored: "+what, "id", id, "err", err)
				return
			}
		}
	}()
}

// maybeStored reports whether what a store answered with err may have been
// done: it is no refusal.
func maybeStored(err error) bool {
	var ae *apiError
	return err != nil && !errors.As(err, &ae) && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrQuotaExceeded)
}

// failed records that sb, which its node may have started, could not be
// started, so that the reaper removes it.
func (s *Server) failed(ctx context.Context, sb store.Sandbox, ne proto.NodeEvent) error {
	sb.State = proto.StateError
	if err := s.cfg.Store.UpdateSandbox(ctx, sb, aboutSandbox(sb, ne)); err != nil {
		return err
	}
	now := time.Now().UTC()
	return s.cfg.Store.SetSandboxExpiry(ctx, sb.ID, &now)
}

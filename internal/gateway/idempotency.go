package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A client that lost the answer of a create can't tell whether there is a
// sandbox now. With an Idempotency-Key it sends the request again: the first one
// to come does the work, and its answer is kept for the others.

const (
	// callKept is how long an answer is given again.
	callKept = 24 * time.Hour
	// callLock is after how long without a sign of life a running call counts as
	// one whose gateway died. It is renewed well before.
	callLock  = time.Minute
	callRenew = 20 * time.Second
	// callStoreTimeout bounds one write about a call.
	callStoreTimeout = 5 * time.Second
	maxCallKey       = 255
)

// idempotent makes h happen once for each Idempotency-Key of a caller. Only a
// success is kept: after an error the same key may try again.
func (s *Server) idempotent(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		keys, given := r.Header[proto.HeaderIdempotencyKey]
		if !given {
			h(w, r)
			return
		}
		key := keys[0]
		if len(keys) != 1 || key == "" || len(key) > maxCallKey || strings.ContainsFunc(key, func(c rune) bool { return c < ' ' || c > '~' }) {
			s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "Idempotency-Key must be 1 to 255 printable ASCII characters"})
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<20))
		if err != nil {
			if tooLarge := bodyTooLarge(err); tooLarge != nil {
				err = tooLarge
			} else {
				err = &apiError{code: http.StatusBadRequest, msg: "the request body was cut short"}
			}
			s.writeErr(w, r, err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		c, now := callerOf(r), time.Now().UTC()
		who := c.owner
		if c.policy != nil { // it must not learn what other keys of the owner did
			who += "\x00" + c.keyID
		}
		call := store.IdempotentCall{
			ID:          store.HashKey(who + "\x00\x00" + key),
			Fingerprint: s.fingerprint(r.Method, r.URL.Path, body),
			Token:       randomToken(""),
			LockedUntil: now.Add(callLock),
			ExpiresAt:   now.Add(callKept),
		}
		var old store.IdempotentCall
		var began bool
		err = s.recorded(func() (err error) {
			old, began, err = s.cfg.Store.BeginCall(r.Context(), call, now)
			return err
		})
		switch {
		case err != nil:
			s.writeErr(w, r, s.storeErr(err)) // rather nothing than twice
		case began:
			s.runCall(w, r, call, h)
		case old.Fingerprint != call.Fingerprint:
			s.writeErr(w, r, &apiError{code: http.StatusConflict, kind: proto.CodeKeyReused, msg: "this Idempotency-Key came with another request before"})
		case old.Status == 0:
			s.writeErr(w, r, &apiError{code: http.StatusConflict, kind: proto.CodeCallInProgress, retry: true, retryAfter: 1, msg: "the first request with this Idempotency-Key is still running, try again"})
		default:
			w.Header().Set(proto.HeaderReplayed, "true")
			writeKept(w, old.Status, old.Body)
		}
	}
}

func writeKept(w http.ResponseWriter, status int, body string) {
	if body != "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	io.WriteString(w, body)
}

// runCall answers with h and keeps a success. The answer is written once it is
// kept: a client that has it can rely on that.
func (s *Server) runCall(w http.ResponseWriter, r *http.Request, call store.IdempotentCall, h http.HandlerFunc) {
	stop := make(chan struct{})
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		s.renewCall(call, stop)
	}()
	rec := &keptAnswer{header: w.Header(), status: http.StatusOK}
	done := false
	write := func(f func(context.Context) error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), callStoreTimeout)
		defer cancel()
		// A call left as it is refuses its key until callLock is over.
		failed := false
		err := s.recorded(func() error {
			err := f(ctx)
			if failed && errors.Is(err, store.ErrNotFound) {
				return nil // the first time did it
			}
			failed = err != nil
			return err
		})
		if err != nil {
			s.log.ErrorContext(ctx, "the end of a request with an Idempotency-Key is not recorded", "method", r.Method, "path", r.URL.Path, "err", err)
			if !errors.Is(err, store.ErrNotFound) {
				s.later("the end of a request with an Idempotency-Key", call.ID, f)
			}
		}
	}
	defer func() {
		close(stop)
		<-renewed
		if !done || rec.status < 200 || rec.status > 299 {
			write(func(ctx context.Context) error { return s.cfg.Store.DropCall(ctx, call.ID, call.Token) })
		} else {
			write(func(ctx context.Context) error {
				return s.cfg.Store.FinishCall(ctx, call.ID, call.Token, rec.status, rec.body.String(), time.Now().UTC().Add(callKept))
			})
		}
		if done {
			w.WriteHeader(rec.status)
			w.Write(rec.body.Bytes())
		}
	}()
	h(rec, r)
	done = true
}

// renewCall keeps others from taking over a call that takes long.
func (s *Server) renewCall(call store.IdempotentCall, stop <-chan struct{}) {
	t := time.NewTicker(callRenew)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(s.baseCtx, callStoreTimeout)
			err := s.cfg.Store.RenewCall(ctx, call.ID, call.Token, time.Now().UTC().Add(callLock))
			cancel()
			if err != nil && s.baseCtx.Err() == nil {
				s.log.WarnContext(ctx, "a request with an Idempotency-Key is not renewed, will retry", "err", err)
			}
		}
	}
}

// keptAnswer holds an answer back. Headers go to the real one.
type keptAnswer struct {
	header http.Header
	status int
	wrote  bool
	body   bytes.Buffer
}

func (k *keptAnswer) Header() http.Header { return k.header }

func (k *keptAnswer) WriteHeader(status int) {
	if !k.wrote {
		k.status, k.wrote = status, true
	}
}

func (k *keptAnswer) Write(b []byte) (int, error) {
	k.wrote = true
	return k.body.Write(b)
}

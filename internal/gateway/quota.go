package gateway

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// quotaRetryAfter is the Retry-After, in seconds, of an over-quota answer.
// Room only appears when one of the owner's sandboxes goes away, so it is
// longer than the waits clients take on their own (30 s): they report the
// quota at once instead of holding the caller for retries that cannot help.
const quotaRetryAfter = 60

func quotaError(msg string) error {
	return &apiError{code: http.StatusTooManyRequests, msg: msg, kind: proto.CodeQuotaExceeded, retryAfter: quotaRetryAfter}
}

// lockOwner returns the unlock function for a per-owner mutex. It serializes
// quota check + CreateSandbox within this gateway process; it is only the
// fallback for stores without SandboxQuotaStore (SQL stores do the count and
// insert in one write transaction, safe across HA replicas).
func (s *Server) lockOwner(ownerID string) func() {
	return s.ownerLocks.lock(ownerID)
}

// keyedMutex is one mutex per key. A key takes memory only while someone
// holds its lock or waits for it.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyLock
}

type keyLock struct {
	sync.Mutex
	users int // holder and waiters, guarded by keyedMutex.mu
}

// lock takes the lock of key and returns its unlock function.
func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	l := k.locks[key]
	if l == nil {
		if k.locks == nil {
			k.locks = map[string]*keyLock{}
		}
		l = &keyLock{}
		k.locks[key] = l
	}
	l.users++
	k.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		k.mu.Lock()
		defer k.mu.Unlock()
		if l.users--; l.users == 0 {
			delete(k.locks, key)
		}
	}
}

// createSandbox applies the quotas of the owner and of c's key and inserts
// sb, which c makes. SQL stores check the quota and insert in one transaction
// (CreateSandboxWithQuota); other stores fall back to the in-process per-owner
// mutex.
func (s *Server) createSandbox(ctx context.Context, c caller, sb store.Sandbox) error {
	q := store.Quota{Owner: s.cfg.MaxSandboxesPerOwner}
	if c.policy != nil {
		q.Key = c.policy.MaxConcurrent
	}
	if qs, ok := s.cfg.Store.(store.SandboxQuotaStore); ok {
		err := qs.CreateSandboxWithQuota(ctx, sb, q)
		if errors.Is(err, store.ErrQuotaExceeded) {
			var qe *store.QuotaError
			if errors.As(err, &qe) {
				err = qe
			}
			return quotaError(err.Error())
		}
		return err
	}
	defer s.lockOwner(sb.OwnerID)()
	if err := s.checkQuota(ctx, sb, q); err != nil {
		return err
	}
	return s.cfg.Store.CreateSandbox(ctx, sb)
}

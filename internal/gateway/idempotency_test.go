package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func keyed(key string) map[string]string { return map[string]string{"Idempotency-Key": key} }

func errorCode(rec *httptest.ResponseRecorder) string {
	d, _ := proto.ParseError(rec.Body.Bytes())
	return d.Code
}

// idempotencyNode counts what it is asked to do, by path.
func idempotencyNode(s *testServer, before func(op string)) func(op string) int {
	var mu sync.Mutex
	did := map[string]int{}
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := r.Method + " " + r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if before != nil {
			before(op)
		}
		mu.Lock()
		did[op]++
		mu.Unlock()
		var req struct {
			ID    string `json:"id"`
			NewID string `json:"new_id"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: req.ID + req.NewID, State: proto.StateRunning, Runtime: "local"})
	}))
	return func(op string) int {
		mu.Lock()
		defer mu.Unlock()
		return did[op]
	}
}

func TestIdempotentReplay(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	did := idempotencyNode(s, nil)
	s.addSandbox("sb1", "a")
	for _, c := range []struct{ method, path, body, op string }{
		{"POST", "/v1/sandboxes", `{"metadata":{"a":"b"}}`, "POST sandboxes"},
		{"POST", "/v1/sandboxes/sb1/fork", "", "POST fork"},
		{"POST", "/v1/sandboxes/sb1/pause", "", "POST pause"},
		{"POST", "/v1/sandboxes/sb1/resume", "", "POST resume"},
		{"DELETE", "/v1/sandboxes/sb1", "", "DELETE sb1"},
	} {
		first := s.callWith("a", c.method, c.path, c.body, keyed(c.op))
		again := s.callWith("a", c.method, c.path, c.body, keyed(c.op))
		if first.Code > 299 || first.Code != again.Code || first.Body.String() != again.Body.String() ||
			first.Header().Get("Content-Type") != again.Header().Get("Content-Type") {
			t.Errorf("%s: %d %s, then %d %s", c.op, first.Code, first.Body, again.Code, again.Body)
		}
		if first.Header().Get("Idempotent-Replayed") != "" || again.Header().Get("Idempotent-Replayed") != "true" {
			t.Errorf("%s: replayed %q, then %q", c.op, first.Header(), again.Header())
		}
		if n := did(c.op); n != 1 {
			t.Errorf("%s happened %d times", c.op, n)
		}
	}
	if rec := s.callWith("a", "POST", "/v1/sandboxes", `{}`, keyed("POST sandboxes")); rec.Code != http.StatusConflict || errorCode(rec) != "idempotency_key_reused" {
		t.Errorf("the same key with another body: %d %s", rec.Code, rec.Body)
	}
	if rec := s.callWith("a", "POST", "/v1/sandboxes/sb1/pause", "", keyed("POST resume")); rec.Code != http.StatusConflict {
		t.Errorf("the same key with another path: %d %s", rec.Code, rec.Body)
	}
	// Another owner's keys are their own.
	rec := s.callWith("b", "POST", "/v1/sandboxes", `{"metadata":{"a":"b"}}`, keyed("POST sandboxes"))
	if rec.Code != http.StatusCreated || rec.Header().Get("Idempotent-Replayed") != "" || did("POST sandboxes") != 2 {
		t.Errorf("another owner: %d %s", rec.Code, rec.Body)
	}
	for _, key := range []string{"", strings.Repeat("k", 256), "a\tb", "é"} {
		if rec := s.callWith("a", "POST", "/v1/sandboxes", `{}`, keyed(key)); rec.Code != http.StatusBadRequest {
			t.Errorf("key %q: %d", key, rec.Code)
		}
	}
	if rec := s.callWith("a", "POST", "/v1/sandboxes", strings.Repeat(" ", 1<<20+1), keyed("big")); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a big body: %d", rec.Code)
	}
}

// A restricted key learns nothing from the keys of others with the same owner.
func TestIdempotentCallsOfARestrictedKey(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	idempotencyNode(s, nil)
	s.restrict("a")
	free := s.callWith("a-free", "POST", "/v1/sandboxes", `{}`, keyed("k"))
	mine := s.callWith("a", "POST", "/v1/sandboxes", `{}`, keyed("k"))
	if free.Code != http.StatusCreated || mine.Code != http.StatusCreated || free.Body.String() == mine.Body.String() {
		t.Errorf("%d %s, %d %s", free.Code, free.Body, mine.Code, mine.Body)
	}
}

// Many at once, on two replicas that share a database: one does it, the others
// wait for its answer.
func TestIdempotentCreateAtOnce(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	busy, free := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s := newTestServer(t, st, nil)
	did := idempotencyNode(s, func(op string) {
		if op == "POST sandboxes" {
			once.Do(func() { close(busy) })
			<-free
		}
	})
	const calls = 12
	recs := make([]*httptest.ResponseRecorder, calls)
	var wg sync.WaitGroup
	var refused atomic.Int32
	for i := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				recs[i] = s.callWith("a", "POST", "/v1/sandboxes", `{}`, keyed("k"))
				if recs[i].Code != http.StatusConflict {
					return
				}
				if d, _ := proto.ParseError(recs[i].Body.Bytes()); d.Code != "idempotency_in_progress" || !d.Retryable || d.RetryAfterSec != 1 {
					t.Errorf("while it runs: %s", recs[i].Body)
					return
				}
				refused.Add(1)
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	<-busy
	for refused.Load() < calls-1 {
		time.Sleep(time.Millisecond)
	}
	close(free)
	wg.Wait()
	for _, rec := range recs {
		if rec.Code != http.StatusCreated || rec.Body.String() != recs[0].Body.String() {
			t.Errorf("%d %s, want %s", rec.Code, rec.Body, recs[0].Body)
		}
	}
	if n := did("POST sandboxes"); n != 1 {
		t.Errorf("%d sandboxes were made", n)
	}
}

// After an error, or a client that left, the key does the work anew.
func TestIdempotentAfterAnError(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	var fail atomic.Bool
	fail.Store(true)
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			writeJSON(w, http.StatusInternalServerError, proto.Error{Error: "no"})
			return
		}
		writeJSON(w, http.StatusOK, proto.NodeSandbox{State: proto.StateRunning})
	}))
	if rec := s.callWith("a", "POST", "/v1/sandboxes", `{}`, keyed("k")); rec.Code != http.StatusInternalServerError {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	fail.Store(false)
	rec := s.callWith("a", "POST", "/v1/sandboxes", `{}`, keyed("k"))
	if rec.Code != http.StatusCreated || rec.Header().Get("Idempotent-Replayed") != "" {
		t.Errorf("after an error: %d %s", rec.Code, rec.Body)
	}
}

// lostAnswers is a store whose connection breaks after a write, or before it,
// each first time.
type lostAnswers struct {
	*store.Memory
	before bool
	broke  map[string]bool
}

func (l *lostAnswers) write(name string, do func() error) error {
	if l.broke[name] {
		return do()
	}
	l.broke[name] = true
	if !l.before {
		if err := do(); err != nil {
			return err
		}
	}
	return errDisk
}

func (l *lostAnswers) BeginCall(ctx context.Context, c store.IdempotentCall, now time.Time) (old store.IdempotentCall, began bool, err error) {
	err = l.write("begin", func() (err error) { old, began, err = l.Memory.BeginCall(ctx, c, now); return err })
	return old, began, err
}

func (l *lostAnswers) FinishCall(ctx context.Context, id, token string, status int, body string, expires time.Time) error {
	return l.write("finish", func() error { return l.Memory.FinishCall(ctx, id, token, status, body, expires) })
}

func (l *lostAnswers) DropCall(ctx context.Context, id, token string) error {
	return l.write("drop", func() error { return l.Memory.DropCall(ctx, id, token) })
}

// A broken connection to the store does not leave the key of a request that is
// over as one that still runs.
func TestIdempotentWhenTheStoreBreaks(t *testing.T) {
	for _, before := range []bool{true, false} {
		st := &lostAnswers{Memory: store.NewMemory(), before: before, broke: map[string]bool{}}
		s := newTestServer(t, st, nil)
		fail, made := true, 0
		s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if fail {
				writeJSON(w, http.StatusInternalServerError, proto.Error{Error: "no"})
				return
			}
			if r.Method == http.MethodPost {
				made++
			}
			writeJSON(w, http.StatusOK, proto.NodeSandbox{State: proto.StateRunning})
		}))
		if rec := s.callWith("a", "POST", "/v1/sandboxes", `{}`, keyed("k")); rec.Code != http.StatusInternalServerError {
			t.Fatalf("before %v: %d %s", before, rec.Code, rec.Body)
		}
		fail = false
		first := s.callWith("a", "POST", "/v1/sandboxes", `{}`, keyed("k"))
		if first.Code != http.StatusCreated {
			t.Fatalf("before %v: after an error: %d %s", before, first.Code, first.Body)
		}
		again := s.callWith("a", "POST", "/v1/sandboxes", `{}`, keyed("k"))
		if again.Code != http.StatusCreated || again.Body.String() != first.Body.String() || made != 1 {
			t.Errorf("before %v: again: %d %s, made %d, want %s", before, again.Code, again.Body, made, first.Body)
		}
		if len(st.broke) != 3 {
			t.Errorf("before %v: broke only %v", before, st.broke)
		}
	}
}

// noCalls can't keep calls.
type noCalls struct{ *store.Memory }

func (noCalls) BeginCall(context.Context, store.IdempotentCall, time.Time) (store.IdempotentCall, bool, error) {
	return store.IdempotentCall{}, false, errDisk
}

func TestIdempotentWithoutAStore(t *testing.T) {
	s := newTestServer(t, noCalls{store.NewMemory()}, nil)
	did := idempotencyNode(s, nil)
	if rec := s.callWith("a", "POST", "/v1/sandboxes", `{}`, keyed("k")); rec.Code != http.StatusServiceUnavailable || did("POST sandboxes") != 0 {
		t.Errorf("%d %s, %d made", rec.Code, rec.Body, did("POST sandboxes"))
	}
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func hotStore(t *testing.T) (*SQL, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.db")
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	now := time.Now()
	for i := range 20 {
		id := fmt.Sprint("sb", i)
		if err := errors.Join(
			s.CreateSandbox(t.Context(), Sandbox{ID: id, OwnerID: "o", State: proto.StateRunning, CreatedAt: now, UpdatedAt: now}),
			s.CreateAPIKey(t.Context(), APIKey{ID: id, OwnerID: "o", Hash: HashKey(id), CreatedAt: now})); err != nil {
			t.Fatal(err)
		}
	}
	return s, path
}

func (s *SQL) hotCount() (n int) {
	s.hot.known.Range(func(any, any) bool { n++; return true })
	return n
}

// Every connection has the statements at once, and each caller its own answer.
func TestHotReadsAtOnce(t *testing.T) {
	s, _ := hotStore(t)
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				id := fmt.Sprint("sb", (w+i)%20)
				if sb, err := s.GetSandbox(t.Context(), id); err != nil || sb.ID != id {
					t.Errorf("%s: %q, %v", id, sb.ID, err)
				}
				if k, err := s.LookupAPIKey(t.Context(), HashKey(id)); err != nil || k.ID != id {
					t.Errorf("the key %s: %q, %v", id, k.ID, err)
				}
			}
		}()
	}
	wg.Wait()
	if n := s.hotCount(); n != 2 {
		t.Errorf("%d statements are kept, want 2", n)
	}
	if _, err := s.GetSandbox(t.Context(), "nobody"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}

// A statement keeps no answer: what another connection wrote is there at once.
func TestHotReadsSeeEveryWrite(t *testing.T) {
	s, path := hotStore(t)
	hash := HashKey("sb1")
	if _, err := s.LookupAPIKey(t.Context(), hash); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeAPIKey(t.Context(), "sb1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupAPIKey(t.Context(), hash); err == nil {
		t.Error("a revoked key still works")
	}
	// Another gateway on the same file, which also changes a table.
	other, err := sql.Open("sqlite", NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := s.GetSandbox(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"ALTER TABLE sandboxes ADD COLUMN of_a_newer_version TEXT",
		"UPDATE sandboxes SET state = 'paused' WHERE id = 'sb2'",
	} {
		if _, err := other.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if sb, err := s.GetSandbox(t.Context(), "sb2"); err != nil || sb.State != proto.StatePaused {
		t.Errorf("after the change of another process: %q, %v", sb.State, err)
	}
}

// The first caller may be gone before the statement is there; the next one is
// not to suffer for it. After Close there is none, and no new one.
func TestHotReadsOfACallerThatLeaves(t *testing.T) {
	s, _ := hotStore(t)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.GetSandbox(gone, "sb1"); !errors.Is(err, context.Canceled) {
		t.Errorf("for a caller that left: %v", err)
	}
	if _, err := s.GetSandbox(t.Context(), "sb1"); err != nil {
		t.Error(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := s.GetSandbox(t.Context(), "sb1"); err == nil {
			t.Error("a closed store answers")
		}
		if _, err := s.LookupAPIKey(t.Context(), "x"); err == nil {
			t.Error("a closed store answers")
		}
	}
	if err := s.Close(); err != nil {
		t.Errorf("closed twice: %v", err)
	}
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"sync"
)

// hotReads are the reads that every request of the API makes: which key is this,
// and where is its sandbox. SQLite took half of their time to parse them again.
//
// On SQLite each is a statement of rdb, which database/sql prepares once on every
// connection. On Postgres pgx already prepares what a connection asks twice, by
// its text, unless the DSN tells it not to because of a pooler in between
// (default_query_exec_mode); a statement of ours would do it regardless. So there
// only the text with its $1 is kept.
type hotReads struct {
	mu     sync.Mutex
	known  sync.Map // the query as written -> hotRead
	closed bool
}

type hotRead struct {
	q    string
	stmt *sql.Stmt // nil on Postgres
}

// hotRow is queryRow for one of the hotReads. q has to be a constant: each is
// kept until Close.
func (s *SQL) hotRow(ctx context.Context, q string, args ...any) *sql.Row {
	h, ok := s.hot.known.Load(q)
	if !ok {
		h = s.prepareHot(ctx, q)
	}
	defer s.timed("read")()
	switch h := h.(type) {
	case hotRead:
		if h.stmt != nil {
			return h.stmt.QueryRowContext(ctx, args...)
		}
		return s.rdb.QueryRowContext(ctx, h.q, args...)
	default: // it says what is wrong
		return s.rdb.QueryRowContext(ctx, s.rebind(q), args...)
	}
}

// prepareHot returns the hotRead for q, or nil when it can't be prepared now: a
// caller that went away, or a store that is closed.
func (s *SQL) prepareHot(ctx context.Context, q string) any {
	h := hotRead{q: s.rebind(q)}
	if !s.pg {
		var err error
		if h.stmt, err = s.rdb.PrepareContext(ctx, h.q); err != nil {
			return nil
		}
	}
	s.hot.mu.Lock()
	defer s.hot.mu.Unlock()
	if first, ok := s.hot.known.Load(q); ok || s.hot.closed {
		if h.stmt != nil {
			h.stmt.Close()
		}
		return first
	}
	s.hot.known.Store(q, h)
	return h
}

func (s *SQL) closeHot() (err error) {
	s.hot.mu.Lock()
	defer s.hot.mu.Unlock()
	s.hot.closed = true
	s.hot.known.Range(func(_, h any) bool {
		if stmt := h.(hotRead).stmt; stmt != nil {
			err = errors.Join(err, stmt.Close())
		}
		return true
	})
	return err
}

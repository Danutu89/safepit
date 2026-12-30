package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Those who write to SQLite at the same moment share a transaction, and with it
// the flush of its commit. While one commit runs the others line up, and the
// next transaction takes them all, one after the other and each in a savepoint.
// Nobody hears how theirs went before the commit has returned, so nobody acts
// on what another one wrote and the disk does not have yet.
//
// Sharing is only a shortcut. A write that finds nobody else goes the plain way
// (execAlone, withTxAlone), and so does each of those whose transaction broke
// before its commit. That is what a full disk, a failing one or an interrupted
// statement does: SQLite then undoes all of it, savepoints too.
const (
	// sharedMax and sharedTime are when a transaction takes in nobody more. A
	// slow one holds back only those that are in with it.
	sharedMax  = 64
	sharedTime = 10 * time.Millisecond
)

// write is one turn at the database.
type write struct {
	ctx context.Context
	// do works in a transaction it may share. It can run again, as after
	// SQLITE_BUSY, and touches nothing but the transaction and its results.
	do func(*sql.Tx) error
	// alone is all of it without sharing: transaction, retries, boundWAL.
	alone func() error
	long  bool // it holds the database for a while: nobody shares with it

	begun    atomic.Bool // by the writer, or never to be: its caller left
	err      error
	panicked any
	done     chan struct{}
}

// writers is who waits to write.
type writers struct {
	db        *sql.DB
	committed func(n int)   // called after a commit that n writes shared
	time      time.Duration // sharedTime, or more in a test
	turns     *turns        // with the other processes of this file; nil: none

	mu      sync.Mutex
	queue   []*write
	running bool // work is, in one goroutine
}

// run does j and returns its error. Whoever gives up is let go until j begins.
func (w *writers) run(j *write) error {
	j.done = make(chan struct{})
	w.mu.Lock()
	w.queue = append(w.queue, j)
	if !w.running {
		w.running = true
		go w.work()
	}
	w.mu.Unlock()
	select {
	case <-j.done:
	case <-j.ctx.Done():
		if j.begun.CompareAndSwap(false, true) {
			return j.ctx.Err()
		}
		<-j.done
	}
	if j.panicked != nil {
		panic(j.panicked)
	}
	return j.err
}

// work does what waits, in its order, until nothing does.
func (w *writers) work() {
	for {
		w.mu.Lock()
		if len(w.queue) == 0 {
			w.queue, w.running = nil, false
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
		endTurn := w.turns.take()
		w.mu.Lock()
		n := 1
		for !w.queue[0].long && n < min(len(w.queue), sharedMax) && !w.queue[n].long {
			n++
		}
		next := w.queue[:n:n]
		w.queue = w.queue[n:]
		w.mu.Unlock()
		if n == 1 {
			if next[0].begun.CompareAndSwap(false, true) {
				next[0].byItself()
			}
			endTurn()
			continue
		}
		late := w.share(next)
		endTurn()
		if len(late) > 0 {
			w.mu.Lock()
			w.queue = append(late, w.queue...)
			w.mu.Unlock()
		}
	}
}

// share does next in one transaction, and returns those it has no time for.
func (w *writers) share(next []*write) (late []*write) {
	// Not the context of one of them: the others don't end with it.
	tx, err := w.db.BeginTx(context.Background(), nil)
	if err != nil {
		for _, j := range next {
			if j.begun.CompareAndSwap(false, true) {
				j.byItself()
			}
		}
		return nil
	}
	var in []*write
	good := true
	for start := time.Now(); len(next) > 0 && good && (len(in) == 0 || time.Since(start) < w.time); next = next[1:] {
		if j := next[0]; j.begun.CompareAndSwap(false, true) {
			in = append(in, j)
			good = j.within(tx)
		}
	}
	if good {
		err = tx.Commit()
	} else {
		tx.Rollback()
	}
	if !good || isBusyErr(err) { // nothing of it is stored
		for _, j := range in {
			if j.panicked != nil {
				close(j.done)
			} else {
				j.byItself()
			}
		}
		return next
	}
	for _, j := range in {
		if err != nil {
			// Also for one that failed by itself: that may be because of what
			// another one wrote, and that is gone.
			j.err = fmt.Errorf("store: commit: %w", err)
		}
		close(j.done)
	}
	if err == nil {
		w.committed(len(in))
	}
	return next
}

// within does j in a savepoint of tx, and undoes it when it fails. It reports
// whether tx still holds what the others did.
func (j *write) within(tx *sql.Tx) bool {
	ctx := context.Background()
	if _, err := tx.ExecContext(ctx, "SAVEPOINT one"); err != nil {
		return false
	}
	j.catch(func() error { return j.do(tx) })
	if j.err != nil || j.panicked != nil {
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO one"); err != nil {
			return false
		}
	}
	_, err := tx.ExecContext(ctx, "RELEASE one")
	return err == nil
}

func (j *write) byItself() {
	j.catch(j.alone)
	close(j.done)
}

// catch keeps a panic for the caller of run: this goroutine is everybody's.
func (j *write) catch(f func() error) {
	defer func() { j.panicked = recover() }()
	j.err = f()
}

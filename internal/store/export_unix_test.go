//go:build unix

package store

import (
	"context"
	"syscall"
	"time"
)

// Turn is a process that takes turns on a file.
type Turn struct{ t *turns }

func OpenTurn(path string) Turn      { return Turn{openTurns(path)} }
func (t Turn) Take() (end func())    { return t.t.take() }
func (t Turn) Close()                { t.t.close() }
func HoldTurn(path string) (ok bool) { return lockUntil(openTurns(path).turn, time.Now()) }

// Old makes the turn one that lasted long enough.
func (t Turn) Old() { t.t.since = time.Time{} }

// InLine waits until t, which another goroutine takes, is first in the line.
func (t Turn) InLine(ctx context.Context) {
	look := openTurns(t.t.turn.Name()[:len(t.t.turn.Name())-len("-turn")])
	defer look.close()
	for ctx.Err() == nil && lockUntil(look.next, time.Now()) {
		flock(look.next, syscall.LOCK_UN)
		time.Sleep(time.Millisecond)
	}
}

// HasTurns is whether the last write of s had a turn.
func HasTurns(s *SQL) bool { return s.writers.turns != nil && s.writers.turns.wait == turnWait }

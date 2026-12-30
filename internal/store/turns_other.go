//go:build !unix

package store

// turns is nothing here: processes wait for SQLite's own lock.
type turns struct{}

func openTurns(string) *turns       { return nil }
func (t *turns) take() (end func()) { return func() {} }
func (t *turns) close()             {}

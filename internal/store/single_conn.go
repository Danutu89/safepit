package store

// SingleConn reports whether all calls share one connection, as with SQLite.
// Those made at the same time take turns, and hold up everybody else's.
func (s *SQL) SingleConn() bool { return !s.pg }

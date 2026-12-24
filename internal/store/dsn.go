package store

import "strings"

// DSNKind returns the part of a store setting that is safe to show in an
// error: everything before the first separator. The rest of a mistyped
// Postgres DSN may hold a password.
func DSNKind(dsn string) string {
	if i := strings.IndexAny(dsn, ":/@=? "); i >= 0 {
		return dsn[:i]
	}
	return dsn
}

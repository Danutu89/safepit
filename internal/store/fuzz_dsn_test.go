package store

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// FuzzPostgresDSNHidesPassword: a DSN that cannot be parsed is refused with an
// error that does not show the password. DSNs that do parse are skipped: they
// would open a connection.
func FuzzPostgresDSNHidesPassword(f *testing.F) {
	const secret = "hunter2secret"
	for _, s := range [][2]string{
		{"app:", "%zz@db/safepit"},           // bad escape
		{"app:", ""},                         // no host: the password reads as a port
		{"app:", "/x@db/safepit"},            // unescaped slash
		{"app:", "#x@db/safepit"},            // unescaped hash
		{"app:", "?x@db/safepit"},            // unescaped question mark
		{"app:a@", ":@db/safepit"},           // unescaped at sign
		{"app:", " x@db/safepit"},            // space
		{"app:", "\x7f@db/safepit"},          // control character
		{"app:", "@db:port/safepit"},         // bad port
		{"app:", "@db/safepit?sslmode=nope"}, // bad option
		{"db/safepit?password=", "&sslmode=nope"},
		{"db/safepit?sslmode=nope&password=x%20", ""},
	} {
		f.Add(false, s[0], s[1])
		f.Add(true, s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, long bool, before, after string) {
		dsn := "postgres://"
		if long {
			dsn = "postgresql://"
		}
		dsn += before + secret + after
		if _, err := pgx.ParseConfig(dsn); err == nil {
			t.Skip()
		}
		st, err := Open(dsn)
		if err == nil {
			st.Close()
			t.Fatalf("Open(%q) succeeded", dsn)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("Open(%q) shows the password: %v", dsn, err)
		}
	})
}

// FuzzDSNKind: what an error shows of an unknown setting is only its start,
// up to the first separator.
func FuzzDSNKind(f *testing.F) {
	f.Add("postgress://app:hunter2@db/safepit")
	f.Add("host=db password=hunter2")
	f.Add("://hunter2")
	f.Add("")
	f.Fuzz(func(t *testing.T, dsn string) {
		kind := DSNKind(dsn)
		if !strings.HasPrefix(dsn, kind) || strings.ContainsAny(kind, ":/@=? ") {
			t.Fatalf("DSNKind(%q) = %q", dsn, kind)
		}
		if rest := dsn[len(kind):]; rest != "" && !strings.ContainsAny(rest[:1], ":/@=? ") {
			t.Fatalf("DSNKind(%q) = %q stops at %q", dsn, kind, rest[:1])
		}
	})
}

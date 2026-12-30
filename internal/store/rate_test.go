package store_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// The shared rate limit is asked with every request: one statement, and none
// that goes through the windows of all keys.
func TestRateLimitBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	st, err := store.OpenSQLiteWith("sqlite-counting", path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ask := func(n int, at time.Time) {
		t.Helper()
		for i := range n {
			if _, _, err := st.AllowRate(t.Context(), fmt.Sprint("k", i%20), at, 1, 5); err != nil {
				t.Fatal(err)
			}
		}
	}
	windows := func(want int) {
		t.Helper()
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM rate_windows").Scan(&n); err != nil || n != want {
			t.Fatalf("%d windows, %v, want %d", n, err, want)
		}
	}
	start := time.Unix(1700000000, 0)
	before := dbNow()
	for sec := range 100 {
		ask(20, start.Add(time.Duration(sec)*time.Second))
	}
	if got := dbNow().sub(before); got.statements > 2000+20 {
		t.Errorf("2,000 requests cost %d statements, more than one each and 20 for the rest", got.statements)
	}
	windows(2000)
	prune := func(sec, window int64, want int) {
		t.Helper()
		if err := st.PruneRates(t.Context(), start.Add(time.Duration(sec)*time.Second), window); err != nil {
			t.Fatal(err)
		}
		windows(want)
	}
	prune(80, 1, 1600)   // what is from before second 20
	prune(100, 90, 1600) // a long window may have begun at second 10
	prune(100, 1, 1200)
	prune(1000, 1, 0)
}

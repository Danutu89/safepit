package store_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// The shared rate limit is asked with every request. To clear the windows that
// are over goes through all of them, so that is not done each time; but it is
// done.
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
	for sec := range 60 {
		ask(20, start.Add(time.Duration(sec)*time.Second))
	}
	if got := dbNow().sub(before); got.statements > 1200+20 {
		t.Errorf("1,200 requests in 60 s cost %d statements, more than one each and 20 for the rest", got.statements)
	}
	windows(1200)
	ask(20, start.Add(80*time.Second)) // what is from before second 20 goes
	windows(820)
	ask(20, start.Add(85*time.Second)) // not yet again
	windows(840)
	ask(20, start.Add(-time.Second)) // the clock was set back
	ask(20, start.Add(time.Hour))
	windows(20)
}

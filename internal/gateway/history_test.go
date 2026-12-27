package gateway

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// History stays unless a retention is set.
func TestReaperPrunesHistoryOnlyWhenAsked(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retention time.Duration
		want      int
	}{{"off", 0, 2}, {"on", 48 * time.Hour, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "s.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			s := newTestServer(t, st, func(c *Config) { c.HistoryRetention = tc.retention })
			ctx := context.Background()
			now := time.Now()
			for _, age := range []time.Duration{10 * 365 * 24 * time.Hour, time.Hour} {
				if err := st.AppendUsage(ctx, store.UsageEvent{SandboxID: "sb", OwnerID: "a", Kind: "exec", At: now.Add(-age)}); err != nil {
					t.Fatal(err)
				}
			}
			s.reapExpired(now)
			count := func() int {
				t.Helper()
				l, err := st.ListUsage(ctx, "")
				if err != nil {
					t.Fatal(err)
				}
				return len(l)
			}
			for deadline := time.Now().Add(10 * time.Second); s.pruningHistory.Load() && time.Now().Before(deadline); {
				time.Sleep(5 * time.Millisecond)
			}
			if got := count(); got != tc.want {
				t.Fatalf("%d events left, want %d", got, tc.want)
			}
			if s.historyPrunedAt.IsZero() != (tc.retention == 0) {
				t.Errorf("last prune at %v", s.historyPrunedAt)
			}
		})
	}
}

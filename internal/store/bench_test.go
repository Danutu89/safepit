package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The statements the gateway runs for its requests: LookupAPIKey for every one,
// GetSandbox for every one about a sandbox, AppendUsage before every exec,
// ListSandboxes for every create and fork. SQLite on a disk, with the options
// of the product; SAFEPIT_BENCH_POSTGRES names an empty Postgres database to
// measure instead.
func BenchmarkStore(b *testing.B) {
	const sandboxes = 1000
	ctx := context.Background()
	var st store.Store
	var err error
	if dsn := os.Getenv("SAFEPIT_BENCH_POSTGRES"); dsn != "" {
		st, err = store.OpenPostgres(dsn)
	} else {
		st, err = store.OpenSQLite(filepath.Join(b.TempDir(), "safepit.db"))
	}
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { st.Close() })
	// Names of this run: go test calls a benchmark function more than once.
	run := fmt.Sprintf("b%x", time.Now().UnixNano())
	key := store.APIKey{ID: run, Hash: store.HashKey(run), Name: "bench", CreatedAt: time.Now()}
	if err := st.CreateAPIKey(ctx, key); err != nil {
		b.Fatal(err)
	}
	row := func(i int) store.Sandbox {
		return store.Sandbox{
			ID: fmt.Sprintf("%s-%d", run, i), OwnerID: run, NodeID: "n1", TemplateID: "base", Runtime: "gvisor",
			State: proto.StateRunning, Metadata: map[string]string{"task": "bench"}, CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}
	}
	for i := range sandboxes {
		if err := st.CreateSandbox(ctx, row(i)); err != nil {
			b.Fatal(err)
		}
	}
	next := sandboxes
	for _, bm := range []struct {
		name string
		run  func() error
	}{
		{"LookupAPIKey", func() error { _, err := st.LookupAPIKey(ctx, key.Hash); return err }},
		{"GetSandbox", func() error { _, err := st.GetSandbox(ctx, run+"-7"); return err }},
		{"ListSandboxes1000", func() error { _, err := st.ListSandboxes(ctx, run); return err }},
		{"AppendUsage", func() error {
			return st.AppendUsage(ctx, store.UsageEvent{SandboxID: run + "-7", OwnerID: run, Kind: "exec", At: time.Now()})
		}},
		{"CreateSandbox", func() error { next++; return st.CreateSandbox(ctx, row(next)) }},
	} {
		b.Run(bm.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := bm.run(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

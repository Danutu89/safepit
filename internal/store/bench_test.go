package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/store/storetest"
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

// BenchmarkPostgresStarts is what a gateway writes for a sandbox that starts,
// each of an owner of its own, a hundred at once, with events and a database a
// millisecond away. SAFEPIT_TEST_POSTGRES_DSN names the server.
func BenchmarkPostgresStarts(b *testing.B) {
	p := storetest.NewPGProxy(b, postgresSchema(b))
	st, ctx := pgOpen(b, p.DSN), context.Background()
	withEvents(b, st)
	start := func(i int) error {
		sb := onNode(fmt.Sprint("sb", i))
		sb.OwnerID, sb.State = fmt.Sprint("o", i), proto.StateCreating
		if err := st.CreateSandboxWithQuota(ctx, sb, store.Quota{Owner: 10}); err != nil {
			return err
		}
		sb.State = proto.StateRunning
		if err := st.UpdateSandbox(ctx, sb, stateEvent(sb.ID+"c", sb.ID, "created"), stateEvent(sb.ID+"s", sb.ID, "running")); err != nil {
			return err
		}
		if err := st.AppendUsage(ctx, store.UsageEvent{SandboxID: sb.ID, OwnerID: sb.OwnerID, Kind: "create"}); err != nil {
			return err
		}
		_, err := st.GetSandbox(ctx, sb.ID)
		return err
	}
	var next atomic.Int64
	run := func(n int) {
		var wg sync.WaitGroup
		var left atomic.Int64
		left.Store(int64(n))
		for range 100 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for left.Add(-1) >= 0 {
					if err := start(int(next.Add(1))); err != nil {
						b.Error(err)
						return
					}
				}
			}()
		}
		wg.Wait()
	}
	run(200) // every connection has its statements
	p.SetRTT(time.Millisecond)
	b.ResetTimer()
	run(b.N)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "starts/s")
}

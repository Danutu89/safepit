package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/store/storetest"
)

func TestSQLiteStore(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		s, err := store.OpenSQLite(filepath.Join(t.TempDir(), "safepit.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	})
}

func TestSQLitePragmasAndOpenDSN(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "safepit.db")
	s, err := store.Open("sqlite:" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Check the pragmas on a connection opened with the same DSN.
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, err %v", mode, err)
	}
	var fk int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys = %d, err %v", fk, err)
	}

	m, err := store.Open("memory")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.(*store.Memory); !ok {
		t.Fatalf("memory dsn returned %T", m)
	}
	f, err := store.Open("file:" + filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.(*store.Memory); !ok {
		t.Fatalf("file dsn returned %T", f)
	}
	if _, err := store.Open("bogus"); err == nil {
		t.Fatal("unknown dsn accepted")
	}
}

func TestSQLiteStorePersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "safepit.db")
	s, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSandbox(ctx, store.Sandbox{ID: "s1", OwnerID: "o1", TemplateID: "base", Runtime: "local", State: "running", Metadata: map[string]string{"a": "b"}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	sb, err := s2.GetSandbox(ctx, "s1")
	if err != nil || sb.Metadata["a"] != "b" {
		t.Fatalf("reopen: %+v %v", sb, err)
	}
}

// postgresSchema creates an empty schema in the test Postgres and returns a
// DSN that uses it; the schema is dropped when the test ends.
func postgresSchema(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv("SAFEPIT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SAFEPIT_TEST_POSTGRES_DSN to run the SQL store conformance suite against Postgres (skipped: no Postgres on this machine)")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("SAFEPIT_TEST_POSTGRES_DSN must be a postgres:// URL: %v", err)
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("sptest_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		admin.Close()
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func TestPostgresStore(t *testing.T) {
	if os.Getenv("SAFEPIT_TEST_POSTGRES_DSN") == "" {
		postgresSchema(t) // skips
	}
	storetest.Run(t, func(t *testing.T) store.Store {
		s, err := store.OpenPostgres(postgresSchema(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	})
}

// A burst of requests must wait for a connection, not exhaust the server's.
func TestPostgresConnectionsAreBounded(t *testing.T) {
	s, err := store.OpenPostgres(postgresSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	errs := make(chan error, 300)
	for range cap(errs) {
		go func() {
			_, err := s.ListSandboxes(context.Background(), "")
			errs <- err
		}()
	}
	failed := 0
	for range cap(errs) {
		if err := <-errs; err != nil {
			if failed++; failed == 1 {
				t.Errorf("first failure: %v", err)
			}
		}
	}
	if failed > 0 {
		t.Errorf("%d of %d queries failed", failed, cap(errs))
	}
}

// Gateways that start together on an empty database must all come up.
func TestConcurrentMigrations(t *testing.T) {
	run := func(t *testing.T, open func() (store.Store, error)) {
		start := make(chan struct{})
		errs := make(chan error, 6)
		for range cap(errs) {
			go func() {
				<-start
				s, err := open()
				if err == nil {
					err = s.Close()
				}
				errs <- err
			}()
		}
		close(start)
		for range cap(errs) {
			if err := <-errs; err != nil {
				t.Error(err)
			}
		}
	}
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "safepit.db")
		run(t, func() (store.Store, error) { return store.OpenSQLite(path) })
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := postgresSchema(t)
		run(t, func() (store.Store, error) { return store.OpenPostgres(dsn) })
	})
}

func TestImportStateFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	legacy := filepath.Join(dir, "state.json")
	m, err := store.OpenFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	key := "sp_legacy_key"
	if err := m.CreateAPIKey(ctx, store.APIKey{ID: "k1", OwnerID: "o1", Name: "ci", Hash: store.HashKey(key), Prefix: "sp_legacy"}); err != nil {
		t.Fatal(err)
	}
	revokedAt := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	if err := m.CreateAPIKey(ctx, store.APIKey{ID: "k2", OwnerID: "o2", Name: "old", Hash: store.HashKey("sp_old"), Prefix: "sp_old", RevokedAt: &revokedAt, Policy: "{}", SandboxID: "s1", ParentID: "k1", LastUsedAt: &revokedAt, LastClient: "{}"}); err != nil {
		t.Fatal(err)
	}
	hb := time.Now().UTC().Truncate(time.Microsecond)
	if err := m.UpsertNode(ctx, store.Node{ID: "n1", URL: "http://node", Runtime: "local", Capacity: 3, TokenHash: store.HashKey("tok"), State: "ready", Sandboxes: 1, Version: "0.1.0", Labels: proto.NodeLabels{"kind": "vm"}, LastHeartbeat: hb}); err != nil {
		t.Fatal(err)
	}
	pools := proto.OwnerPools{Prefer: []proto.NodeLabels{{"kind": "vm"}}}
	if _, err := m.SetOwner(ctx, "o1", store.OwnerChange{Pools: &pools}); err != nil {
		t.Fatal(err)
	}
	if err := m.UpsertNode(ctx, store.Node{ID: "own", OwnerID: "o1", Runtime: "local", State: "ready", LastHeartbeat: hb}); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateJoinToken(ctx, store.JoinToken{ID: "jt", OwnerID: "o1", TokenHash: "own:x"}); err != nil {
		t.Fatal(err)
	}
	if err := m.UpsertTemplate(ctx, store.Template{ID: "base", Name: "Base", RootfsKey: "r", KernelKey: "k", VCPUs: 2, MemoryMiB: 1024}); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateSandbox(ctx, store.Sandbox{ID: "s1", OwnerID: "o1", TemplateID: "base", NodeID: "n1", Runtime: "local", State: "paused", Name: "Login page", Metadata: map[string]string{"task": "migrate"}}); err != nil {
		t.Fatal(err)
	}
	if err := m.CreateSandbox(ctx, store.Sandbox{ID: "s2", OwnerID: "o1", TemplateID: "base", NodeID: "n1", Runtime: "local", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteSandbox(ctx, "s2"); err != nil {
		t.Fatal(err)
	}
	if err := m.AppendUsage(ctx, store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "create", Quantity: 1}); err != nil {
		t.Fatal(err)
	}
	if err := m.AppendUsage(ctx, store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "exec", Quantity: 4}); err != nil {
		t.Fatal(err)
	}
	secret := store.Secret{OwnerID: "o1", Name: "gh", Domain: "github.com", Header: "Authorization", Config: "{}", Value: "sealed", UpdatedAt: hb}
	if err := m.CreateSnapshot(ctx, store.Snapshot{ID: "snap-1", OwnerID: "o1", Name: "ready", NodeID: "n1", Runtime: "local", TemplateID: "base", RootOnly: true, State: "ready"}, 0); err != nil {
		t.Fatal(err)
	}
	if err := m.PutSecret(ctx, secret); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddSnapshotKey(ctx, store.KeyOfSandbox, "s1", "the key"); err != nil {
		t.Fatal(err)
	}
	before, _ := m.GetSandbox(ctx, "s1")
	usageBefore, _ := m.ListUsage(ctx, "")

	dbPath := filepath.Join(dir, "safepit.db")
	s, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := store.ImportStateFile(ctx, s, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state.json still present: %v", err)
	}
	if _, err := os.Stat(legacy + ".imported"); err != nil {
		t.Fatalf("state.json.imported missing: %v", err)
	}
	if n, err := s.GetNode(ctx, "own"); err != nil || n.OwnerID != "o1" {
		t.Fatalf("the node of an owner: %+v %v", n, err)
	}
	if n, err := s.GetNode(ctx, "n1"); err != nil || n.Labels.String() != "kind=vm" {
		t.Fatalf("the labels of a node: %+v %v", n, err)
	}
	if o, err := s.GetOwner(ctx, "o1"); err != nil || o.Pools == nil || !reflect.DeepEqual(*o.Pools, pools) {
		t.Fatalf("the pools of an owner: %+v %v", o, err)
	}
	if jt, err := s.GetJoinToken(ctx, "jt"); err != nil || jt.OwnerID != "o1" {
		t.Fatalf("the join token of an owner: %+v %v", jt, err)
	}
	gotKey, err := s.LookupAPIKey(ctx, store.HashKey(key))
	if err != nil || gotKey.OwnerID != "o1" {
		t.Fatalf("imported key: %+v %v", gotKey, err)
	}
	if _, err := s.LookupAPIKey(ctx, store.HashKey("sp_old")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoked imported key: %v", err)
	}
	if k, err := s.GetAPIKey(ctx, "k2"); err != nil || k.Policy != "{}" || k.SandboxID != "s1" || k.ParentID != "k1" ||
		k.LastUsedAt == nil || !k.LastUsedAt.Equal(revokedAt) || k.LastClient != "{}" {
		t.Fatalf("imported bound key: %+v %v", k, err)
	}
	secret.CreatedAt, secret.Version = hb, 1
	if l, err := s.ListSecrets(ctx, ""); err != nil || len(l) != 1 || l[0] != secret {
		t.Fatalf("imported secrets: %+v %v", l, err)
	}
	if l, err := s.ListSnapshots(ctx, ""); err != nil || len(l) != 1 || l[0].Name != "ready" || !l[0].RootOnly {
		t.Fatalf("imported snapshots: %+v %v", l, err)
	}
	if k, err := s.GetSnapshotKey(ctx, store.KeyOfSandbox, "s1"); err != nil || k != "the key" {
		t.Fatalf("imported snapshot key: %q %v", k, err)
	}
	n, err := s.GetNode(ctx, "n1")
	if err != nil || n.Capacity != 3 || n.Sandboxes != 1 || !n.LastHeartbeat.Equal(hb) {
		t.Fatalf("imported node: %+v %v", n, err)
	}
	tpl, err := s.GetTemplate(ctx, "base")
	if err != nil || tpl.Name != "Base" || tpl.VCPUs != 2 {
		t.Fatalf("imported template: %+v %v", tpl, err)
	}
	sb, err := s.GetSandbox(ctx, "s1")
	if err != nil || sb.State != "paused" || sb.Metadata["task"] != "migrate" ||
		!sb.CreatedAt.Equal(before.CreatedAt) || sb.Name != before.Name || !sb.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("imported sandbox: %+v want %+v err %v", sb, before, err)
	}
	if _, err := s.GetSandbox(ctx, "s2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("imported soft-deleted sandbox: %v", err)
	}
	list, _ := s.ListSandboxes(ctx, "o1")
	if len(list) != 1 || list[0].ID != "s1" {
		t.Fatalf("imported list: %+v", list)
	}
	usage, err := s.ListUsage(ctx, "")
	if err != nil || len(usage) != len(usageBefore) {
		t.Fatalf("imported usage: %+v %v", usage, err)
	}
	for i := range usage {
		if usage[i].ID != usageBefore[i].ID || usage[i].Kind != usageBefore[i].Kind ||
			usage[i].Quantity != usageBefore[i].Quantity || !usage[i].At.Equal(usageBefore[i].At) {
			t.Fatalf("usage[%d] = %+v want %+v", i, usage[i], usageBefore[i])
		}
	}
	// New usage ids continue after the imported ones.
	if err := s.AppendUsage(ctx, store.UsageEvent{SandboxID: "s1", OwnerID: "o1", Kind: "destroy"}); err != nil {
		t.Fatal(err)
	}
	usage, _ = s.ListUsage(ctx, "s1")
	if len(usage) != len(usageBefore)+1 || usage[len(usage)-1].ID <= usageBefore[len(usageBefore)-1].ID {
		t.Fatalf("usage after import: %+v (before %+v)", usage, usageBefore)
	}

	// Import is a no-op when the legacy file is gone.
	if err := store.ImportStateFile(ctx, s, legacy); err != nil {
		t.Fatalf("second import: %v", err)
	}
}

// TestSQLiteStoreWithAnotherInstanceOpen runs the conformance suite against
// a store opened while a second instance (standing in for another process)
// already holds the same SQLite file open.
func TestSQLiteStoreWithAnotherInstanceOpen(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		path := filepath.Join(t.TempDir(), "safepit.db")
		holder, err := store.Open("sqlite:" + path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { holder.Close() })
		s, err := store.Open("sqlite:" + path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	})
}

// TestSQLiteMultipleInstancesConcurrentWrites opens the same SQLite file as
// two separate stores (two processes share the file, WAL, one file) and makes
// them write the same rows concurrently. Every write must succeed and the
// end state must be consistent.
func TestSQLiteMultipleInstancesConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "safepit.db")
	s1, err := store.Open("sqlite:" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	s2, err := store.Open("sqlite:" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	if err := s1.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base", RootfsKey: "r", KernelKey: "k"}); err != nil {
		t.Fatal(err)
	}
	if err := s1.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: "ready"}); err != nil {
		t.Fatal(err)
	}
	if err := s1.CreateSandbox(ctx, store.Sandbox{ID: "shared", OwnerID: "o1", TemplateID: "base", NodeID: "n1", Runtime: "local", State: "creating"}); err != nil {
		t.Fatal(err)
	}

	const workers = 12
	const perWorker = 8
	stores := []store.Store{s1, s2}
	var wg sync.WaitGroup
	errCh := make(chan error, workers*perWorker*3)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				st := stores[(w+i)%2]
				// Insert distinct sandboxes.
				id := fmt.Sprintf("sb-%d-%d", w, i)
				if err := st.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: "o1", TemplateID: "base", NodeID: "n1", Runtime: "local", State: "running"}); err != nil {
					errCh <- fmt.Errorf("create %s: %w", id, err)
				}
				// Update the same row from both instances.
				sb, err := st.GetSandbox(ctx, "shared")
				if err != nil {
					errCh <- fmt.Errorf("get shared: %w", err)
					continue
				}
				sb.State = fmt.Sprintf("state-%d-%d", w, i)
				if err := st.UpdateSandbox(ctx, sb); err != nil {
					errCh <- fmt.Errorf("update shared: %w", err)
				}
				// Upsert the same node row from both instances.
				if err := st.UpsertNode(ctx, store.Node{ID: "n1", Runtime: "local", State: fmt.Sprintf("s-%d", i), Capacity: i}); err != nil {
					errCh <- fmt.Errorf("upsert node: %w", err)
				}
				// Append usage from both instances.
				if err := st.AppendUsage(ctx, store.UsageEvent{SandboxID: "shared", OwnerID: "o1", Kind: "exec"}); err != nil {
					errCh <- fmt.Errorf("usage: %w", err)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	list, err := s1.ListSandboxes(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1+workers*perWorker {
		t.Fatalf("sandboxes = %d, want %d", len(list), 1+workers*perWorker)
	}
	usage, err := s1.ListUsage(ctx, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != workers*perWorker {
		t.Fatalf("usage events = %d, want %d", len(usage), workers*perWorker)
	}
	shared, err := s2.GetSandbox(ctx, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(shared.State, "state-") {
		t.Fatalf("shared sandbox state = %q", shared.State)
	}
}

// TestSQLiteJoinTokenConsumeAcrossInstances: two connections (standing in for
// two processes) on one SQLite file consume a max-uses join token atomically.
func TestSQLiteJoinTokenConsumeAcrossInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "safepit.db")
	a, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := a.CreateJoinToken(ctx, store.JoinToken{
		ID: "jt_two_proc", TokenHash: store.HashKey("spj_two"), CreatedAt: now, MaxUses: 7,
	}); err != nil {
		t.Fatal(err)
	}
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		st := a
		if i%2 == 1 {
			st = b
		}
		go func(st *store.SQL) {
			defer wg.Done()
			if _, err := st.ConsumeJoinToken(ctx, store.HashKey("spj_two"), now); err == nil {
				ok.Add(1)
			} else if !errors.Is(err, store.ErrJoinTokenInvalid) {
				t.Errorf("consume: %v", err)
			}
		}(st)
	}
	wg.Wait()
	if ok.Load() != 7 {
		t.Fatalf("consumed %d times across two instances, want 7", ok.Load())
	}
	got, err := b.GetJoinToken(ctx, "jt_two_proc")
	if err != nil || got.Uses != 7 {
		t.Fatalf("uses = %d, err=%v, want 7", got.Uses, err)
	}
}

// The database holds API key hashes, node token hashes and sandbox metadata:
// only the user running the gateway may read it, WAL included.
func TestSQLiteFilesArePrivate(t *testing.T) {
	ctx := context.Background()
	check := func(t *testing.T, paths ...string) {
		t.Helper()
		for _, p := range paths {
			fi, err := os.Stat(p)
			if err != nil {
				t.Errorf("%s: %v", filepath.Base(p), err)
			} else if fi.Mode().Perm() != 0o600 {
				t.Errorf("%s has mode %o, want 600", filepath.Base(p), fi.Mode().Perm())
			}
		}
	}
	open := func(t *testing.T, path string) *store.SQL {
		t.Helper()
		s, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		if err := s.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}); err != nil {
			t.Fatal(err)
		}
		return s
	}

	t.Run("new", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "safepit.db")
		open(t, path)
		check(t, path, path+"-wal", path+"-shm")
	})
	t.Run("existing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "safepit.db")
		// A second replica holds it open, so the -wal and -shm are there too.
		open(t, path)
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		s := open(t, path)
		check(t, path, path+"-wal", path+"-shm")
		if _, err := s.GetTemplate(ctx, "base"); err != nil {
			t.Fatalf("data lost: %v", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		real, link := filepath.Join(dir, "real.db"), filepath.Join(dir, "link.db")
		open(t, real)
		for _, p := range []string{real, real + "-wal", real + "-shm"} {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		open(t, link)
		check(t, real, real+"-wal", real+"-shm")

		// A link prepared before the first start, to a file still missing.
		real, link = filepath.Join(dir, "later.db"), filepath.Join(dir, "later-link.db")
		if err := os.Symlink("later.db", link); err != nil {
			t.Fatal(err)
		}
		open(t, link)
		check(t, real, real+"-wal", real+"-shm")
	})
}

// Only a duplicate is a conflict. Any other refused write must come out as it
// is: a caller that sees ErrConflict looks for a record that isn't there.
func TestOnlyDuplicatesAreConflicts(t *testing.T) {
	ctx := context.Background()
	run := func(t *testing.T, s *store.SQL, db *sql.DB, block string) {
		if err := s.UpsertTemplate(ctx, store.Template{ID: "base", Name: "base"}); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"sandboxes", "join_tokens", "templates", "api_keys"} {
			if _, err := db.ExecContext(ctx, fmt.Sprintf(block, table)); err != nil {
				t.Fatal(err)
			}
		}
		for name, write := range map[string]func(id string) error{
			"sandbox": func(id string) error {
				return s.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: "o", TemplateID: "base", Runtime: "mock", State: "creating"})
			},
			"join token": func(id string) error {
				return s.CreateJoinToken(ctx, store.JoinToken{ID: id, TokenHash: "hash-" + id})
			},
			"api key": func(id string) error {
				return s.CreateAPIKey(ctx, store.APIKey{ID: id, OwnerID: "o", Hash: "hash-" + id, Prefix: "p"})
			},
			"template": func(id string) error {
				return s.UpsertTemplate(ctx, store.Template{ID: id, Name: "blocked"})
			},
		} {
			if err := write("blocked"); err == nil || errors.Is(err, store.ErrConflict) {
				t.Errorf("%s refused by another constraint: got %v, want an error other than ErrConflict", name, err)
			}
			if name == "template" {
				continue
			}
			if err := write("twice"); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if err := write("twice"); !errors.Is(err, store.ErrConflict) {
				t.Errorf("duplicate %s: got %v, want ErrConflict", name, err)
			}
		}
		// Two templates can't share a name.
		if err := s.UpsertTemplate(ctx, store.Template{ID: "t1", Name: "same"}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertTemplate(ctx, store.Template{ID: "t2", Name: "same"}); !errors.Is(err, store.ErrConflict) {
			t.Errorf("duplicate template name: got %v, want ErrConflict", err)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "safepit.db")
		s, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		run(t, s, db, `CREATE TRIGGER block_%[1]s BEFORE INSERT ON %[1]s WHEN NEW.id = 'blocked'
			BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := postgresSchema(t)
		s, err := store.OpenPostgres(dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		run(t, s, db, `ALTER TABLE %s ADD CHECK (id <> 'blocked')`)
	})
}

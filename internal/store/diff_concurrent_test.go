package store_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// What the concurrent callers fight over: one join token, one owner's quota,
// one rate window and one setting.
const (
	sharedUses  = 25
	sharedQuota = 7
	sharedRate  = 11
	sharedTries = 12 // per worker

	diffWorkers = 6
)

type sharedResult struct {
	Trace                             []string
	Uses, Created, Allowed, Set, Swap int
	Errors                            []string
}

func seedShared(ctx context.Context, st fullStore) error {
	d := &differ{st: st, prefix: "shared-"}
	if err := d.seed(ctx); err != nil {
		return err
	}
	if err := st.SetSetting(ctx, "shared-counter", "0"); err != nil {
		return err
	}
	return st.CreateJoinToken(ctx, store.JoinToken{ID: "shared-j", TokenHash: "shared-jh", CreatedAt: diffBase, MaxUses: sharedUses})
}

// diffWorker runs its own sequence, whose answers do not depend on the other
// workers, between tries on what they all share.
func diffWorker(ctx context.Context, st fullStore, w int, ops []byte) sharedResult {
	d := &differ{st: st, prefix: fmt.Sprintf("w%dx", w)}
	var r sharedResult
	fail := func(what string, err error) {
		if err != nil {
			r.Errors = append(r.Errors, what+": "+err.Error())
		}
	}
	if err := d.seed(ctx); err != nil {
		fail("seed", err)
		return r
	}
	o := &opBytes{b: ops}
	every := max(1, len(ops)/8/sharedTries)
	for i := 0; len(o.b) > 0 || i < every*sharedTries; i++ {
		if len(o.b) > 0 {
			r.Trace = append(r.Trace, strings.ReplaceAll(d.step(ctx, o), d.prefix, ""))
		}
		if i%every != 0 || i/every >= sharedTries {
			continue
		}
		if _, err := st.ConsumeJoinToken(ctx, "shared-jh", diffBase); err == nil {
			r.Uses++
		} else if !errors.Is(err, store.ErrJoinTokenInvalid) {
			fail("consume", err)
		}
		var q *store.QuotaError
		if err := st.CreateSandboxWithQuota(ctx, store.Sandbox{
			ID: fmt.Sprintf("shared-w%d-%d", w, i), OwnerID: "shared-o", TemplateID: "shared-t0", Runtime: "local", State: "creating",
		}, store.Quota{Owner: sharedQuota}); err == nil {
			r.Created++
		} else if !errors.As(err, &q) {
			fail("quota", err)
		}
		ok, _, err := st.AllowRate(ctx, "shared-k", diffBase, 60, sharedRate)
		fail("rate", err)
		if ok {
			r.Allowed++
		}
		ok, err = st.SetSettingIfAbsent(ctx, "shared-first", strconv.Itoa(w))
		fail("set", err)
		if ok {
			r.Set++
		}
		v, err := st.GetSetting(ctx, "shared-counter")
		fail("get", err)
		n, _ := strconv.Atoi(v)
		ok, err = st.SwapSetting(ctx, "shared-counter", v, strconv.Itoa(n+1))
		fail("swap", err)
		if ok {
			r.Swap++
		}
	}
	r.Trace = append(r.Trace, strings.Split(strings.TrimSpace(strings.ReplaceAll(d.state(ctx), d.prefix, "")), "\n")...)
	return r
}

func workerOps(seed uint64, w int) []byte { return randomOps(seed*1000+uint64(w), 500) }

// checkShared compares every worker with a memory store it has for itself,
// and the totals with the limits.
func checkShared(t *testing.T, what string, seed uint64, st fullStore, results map[int]sharedResult) {
	t.Helper()
	if len(results) != diffWorkers {
		t.Fatalf("seed %d, %s: only %d workers answered", seed, what, len(results))
	}
	ctx := context.Background()
	var sum sharedResult
	for w, r := range results {
		if len(r.Errors) > 0 {
			t.Fatalf("seed %d, %s, worker %d: %v", seed, what, w, r.Errors)
		}
		want := (&differ{st: store.NewMemory(), prefix: fmt.Sprintf("w%dx", w)}).run(ctx, workerOps(seed, w))
		diffTraces(t, fmt.Sprintf("seed %d, %s, worker %d", seed, what, w), want, r.Trace)
		sum.Uses += r.Uses
		sum.Created += r.Created
		sum.Allowed += r.Allowed
		sum.Set += r.Set
		sum.Swap += r.Swap
	}
	if sum.Uses != sharedUses || sum.Created != sharedQuota || sum.Allowed != sharedRate || sum.Set != 1 {
		t.Fatalf("seed %d, %s: join uses %d of %d, created %d of %d, allowed %d of %d, first setting %d times",
			seed, what, sum.Uses, sharedUses, sum.Created, sharedQuota, sum.Allowed, sharedRate, sum.Set)
	}
	j, err := st.GetJoinToken(ctx, "shared-j")
	if err != nil || j.Uses != sum.Uses {
		t.Fatalf("seed %d, %s: join token has %d uses, %d were given (%v)", seed, what, j.Uses, sum.Uses, err)
	}
	live, err := st.ListSandboxes(ctx, "shared-o")
	if err != nil || len(live) != sum.Created {
		t.Fatalf("seed %d, %s: %d sandboxes, %d were created (%v)", seed, what, len(live), sum.Created, err)
	}
	if v, err := st.GetSetting(ctx, "shared-counter"); err != nil || v != strconv.Itoa(sum.Swap) {
		t.Fatalf("seed %d, %s: counter is %q after %d swaps (%v)", seed, what, v, sum.Swap, err)
	}
}

// runWorkers runs the workers first, first+step, ... at the same time.
func runWorkers(seed uint64, first, step int, st fullStore) map[int]sharedResult {
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		out = map[int]sharedResult{}
	)
	for w := first; w < diffWorkers; w += step {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := diffWorker(context.Background(), st, w, workerOps(seed, w))
			mu.Lock()
			defer mu.Unlock()
			out[w] = r
		}()
	}
	wg.Wait()
	return out
}

// diffRounds repeats a test with new seeds: a few by default, for
// SAFEPIT_FUZZ_SEQ_TIME when it is set. SAFEPIT_FUZZ_SEQ_SEED replays one seed.
func diffRounds(t *testing.T, few int, round func(t *testing.T, seed uint64)) {
	if v := os.Getenv("SAFEPIT_FUZZ_SEQ_SEED"); v != "" {
		seed, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		round(t, seed)
		return
	}
	var d time.Duration
	if v := os.Getenv("SAFEPIT_FUZZ_SEQ_TIME"); v != "" {
		var err error
		if d, err = time.ParseDuration(v); err != nil {
			t.Fatal(err)
		}
	}
	start, first, n := time.Now(), uint64(1), 0
	if d > 0 {
		first = uint64(start.UnixMilli())
	}
	for ; n < few || time.Since(start) < d; n++ {
		round(t, first+uint64(n))
	}
	t.Logf("%d rounds, first seed %d", n, first)
}

func TestStoresAgreeUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	t.Run("Memory", func(t *testing.T) {
		diffRounds(t, 3, func(t *testing.T, seed uint64) {
			st := store.NewMemory()
			if err := seedShared(ctx, st); err != nil {
				t.Fatal(err)
			}
			checkShared(t, "memory", seed, st, runWorkers(seed, 0, 1, st))
		})
	})
	t.Run("Postgres", func(t *testing.T) {
		st, empty := openDiffPostgres(t)
		diffRounds(t, 2, func(t *testing.T, seed uint64) {
			empty()
			if err := seedShared(ctx, st); err != nil {
				t.Fatal(err)
			}
			checkShared(t, "postgres", seed, st, runWorkers(seed, 0, 1, st))
		})
	})
	// Two gateway processes on one SQLite file.
	t.Run("SQLiteTwoProcesses", func(t *testing.T) {
		dir := t.TempDir()
		diffRounds(t, 2, func(t *testing.T, seed uint64) {
			path := filepath.Join(dir, fmt.Sprintf("%d.db", seed))
			st, err := store.OpenSQLite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := seedShared(ctx, st); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestDiffChild$", "-test.count=1")
			cmd.Env = append(os.Environ(), "SAFEPIT_DIFF_CHILD_DB="+path, "SAFEPIT_DIFF_CHILD_SEED="+strconv.FormatUint(seed, 10))
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			results := runWorkers(seed, 0, 2, st)
			err = cmd.Wait()
			if err != nil {
				t.Fatalf("seed %d: the other process: %v\n%s", seed, err, out.String())
			}
			sc := bufio.NewScanner(&out)
			sc.Buffer(nil, 64<<20)
			for sc.Scan() {
				line, ok := strings.CutPrefix(sc.Text(), "DIFF ")
				if !ok {
					continue
				}
				var theirs map[int]sharedResult
				if err := json.Unmarshal([]byte(line), &theirs); err != nil {
					t.Fatal(err)
				}
				for w, r := range theirs {
					results[w] = r
				}
			}
			checkShared(t, "sqlite, two processes", seed, st, results)
		})
	})
}

// TestDiffChild is the second process of SQLiteTwoProcesses.
func TestDiffChild(t *testing.T) {
	path := os.Getenv("SAFEPIT_DIFF_CHILD_DB")
	if path == "" {
		t.Skip("only runs as a child of TestStoresAgreeUnderConcurrency")
	}
	seed, err := strconv.ParseUint(os.Getenv("SAFEPIT_DIFF_CHILD_SEED"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b, err := json.Marshal(runWorkers(seed, 1, 2, st))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("DIFF %s\n", b)
}

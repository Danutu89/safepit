package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// TestMeasureSleeps prints what a wake from the bucket waits for its gateway: the
// report that nobody may take the sandbox any more, over HTTP on this machine.
// SBX_MEASURE_SLEEPS=1 runs it on SQLite, and SBX_MEASURE_SLEEPS=<a postgres DSN with
// an empty database> on that.
func TestMeasureSleeps(t *testing.T) {
	dsn := os.Getenv("SBX_MEASURE_SLEEPS")
	if dsn == "" {
		t.Skip("set SBX_MEASURE_SLEEPS=1, or to a postgres DSN")
	}
	if dsn == "1" {
		dsn = store.NewSQLiteDSN(filepath.Join(t.TempDir(), "s.db"))
	}
	st, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := newTestServer(t, st, nil)
	const token, sandboxes = "sbn_measure", 500
	now := time.Now().UTC()
	if err := st.UpsertNode(t.Context(), store.Node{ID: "n1", URL: "http://127.0.0.1:1", Runtime: "local", State: "ready", TokenHash: store.HashKey(token), TokenIssuedAt: now, LastHeartbeat: now, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	s.Server.nodes.put(s.newNodeConn("n1", token, "http://127.0.0.1:1"))
	for i := range sandboxes {
		if err := st.CreateSandbox(t.Context(), store.Sandbox{ID: fmt.Sprint("sb", i), OwnerID: "a", TemplateID: "base", NodeID: "n1", Runtime: "local", State: proto.StateHibernated, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	say := func(i int, r proto.SleepReport) time.Duration {
		body, _ := json.Marshal(proto.SleepsRequest{Sandboxes: map[string]proto.SleepReport{fmt.Sprint("sb", i): r}})
		req, _ := http.NewRequest("POST", srv.URL+"/internal/v1/nodes/n1/sleeps", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		from := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			t.Error(err)
			return 0
		}
		defer resp.Body.Close()
		var got proto.SleepsAnswer
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || resp.StatusCode != 200 || len(got.Behind)+len(got.Foreign)+len(got.Gone) > 0 {
			t.Errorf("%d, %+v, %v", resp.StatusCode, got, err)
		}
		return time.Since(from)
	}
	n := int64(0)
	for _, parallel := range []int{1, 32} {
		var took []time.Duration
		for range 4 {
			n += 2
			var mu sync.Mutex
			var wg sync.WaitGroup
			for p := range parallel {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := p; i < sandboxes; i += parallel {
						say(i, proto.SleepReport{Sleep: strings.Repeat("r", 32), N: n})
						d := say(i, proto.SleepReport{N: n + 1})
						mu.Lock()
						took = append(took, d)
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
		}
		slices.Sort(took)
		at := func(q float64) time.Duration { return took[int(q*float64(len(took)-1))].Round(10 * time.Microsecond) }
		t.Logf("%d at a time, %d wakes: median %s, p99 %s, most %s", parallel, len(took), at(.5), at(.99), at(1))
	}
}

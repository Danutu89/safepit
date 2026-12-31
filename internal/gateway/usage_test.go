package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// beat is a heartbeat of node n1 with these totals, and whether they were taken.
func (s *testServer) beat(source string, totals ...proto.UsageTotal) bool {
	s.t.Helper()
	b, _ := json.Marshal(proto.HeartbeatRequest{Features: proto.NodeFeatures, Usage: &proto.NodeUsage{Source: source, Totals: totals}})
	req := httptest.NewRequest("POST", "http://api.test.local/internal/v1/nodes/n1/heartbeat", strings.NewReader(string(b)))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code == 204 {
		return false
	}
	var ans proto.HeartbeatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil || rec.Code != 200 {
		s.t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return ans.UsageTaken
}

type noUsageStore struct{ store.Store }

func (noUsageStore) AddUsage(context.Context, store.UsageSource, []store.UsageTotal, time.Time) error {
	return errors.New("the database is away")
}

func TestUsage(t *testing.T) {
	st := store.NewMemory()
	s, _ := ownerServer(t, st, false, nil)
	one, two, theirs := s.make("a", `{}`), s.make("a", `{}`), s.make("b", `{}`)

	// Counted, but nothing yet.
	if u := s.sandbox("a", one).Usage; u == nil || u.ActiveMs != 0 || u.AsOf.IsZero() {
		t.Fatalf("%+v", u)
	}
	hour := time.Now().UTC().Truncate(time.Hour)
	total := func(id string, back int, ms int64) proto.UsageTotal {
		return proto.UsageTotal{SandboxID: id, Hour: hour.Add(-time.Duration(back) * time.Hour), VCPUs: 2, MemoryMiB: 1024, ActiveMs: ms, EgressBytesIn: 10, EgressBytesOut: 20}
	}
	bad := total(one, 0, -5)
	if !s.beat("x", total(one, 0, 2000), total(one, 1, 1000), total(two, 0, 500), total(theirs, 0, 70), total("sbnobody", 0, 1), bad) {
		t.Fatal("not taken")
	}
	if !s.beat("x", total(one, 0, 2000)) || s.beat("") || s.beat("", total(one, 0, 9000)) || s.beat(strings.Repeat("x", 65), total(one, 0, 9000)) {
		t.Fatal("what was taken and what wasn't")
	}
	u := s.sandbox("a", one).Usage
	if u.ActiveMs != 3000 || u.EgressBytesIn != 20 || u.EgressBytesOut != 40 || time.Since(u.AsOf) > time.Minute {
		t.Fatalf("%+v", u)
	}

	at := func(h int) string { return hour.Add(time.Duration(h) * time.Hour).Format(time.RFC3339) }
	ask := func(query string) proto.Usage {
		t.Helper()
		return admIn[proto.Usage](s, 200, "GET", "/admin/v1/usage?from="+at(-30)+"&to="+at(1)+query, "")
	}
	time.Sleep(5 * time.Millisecond) // for the disks to count at all
	all := ask("")
	for i := range all.Items {
		if n := all.Items[i].DiskMiBSec; n < 1 || n > 4096*3*60 {
			t.Errorf("the disks of a minute at most: %+v", all.Items[i])
		}
		all.Items[i].DiskMiBSec = 0
	}
	if want := []proto.UsageItem{
		{OwnerID: "a", ActiveMs: 3500, VCPUMs: 7000, MemoryMiBSec: 3584, EgressBytesIn: 30, EgressBytesOut: 60},
		{OwnerID: "b", ActiveMs: 70, VCPUMs: 140, MemoryMiBSec: 71, EgressBytesIn: 10, EgressBytesOut: 20},
	}; !slices.Equal(all.Items, want) || all.Final || !all.FinalBefore.Equal(hour.Add(-24*time.Hour)) || len(all.UnmeteredIDs) != 0 {
		t.Fatalf("%+v", all)
	}
	if u := admIn[proto.Usage](s, 200, "GET", "/admin/v1/usage?from="+at(-30)+"&to="+at(-24), ""); !u.Final || len(u.Items) != 0 {
		t.Errorf("%+v", u)
	}
	if u := admIn[proto.Usage](s, 200, "GET", "/admin/v1/usage?from="+at(-30)+"&to="+at(-23), ""); u.Final {
		t.Errorf("%+v", u)
	}
	var got []string
	for _, it := range ask("&by=sandbox&by=hour&owner=a").Items {
		got = append(got, it.SandboxID+" "+it.Start.Format(time.RFC3339))
	}
	want := []string{one + " " + at(-1), one + " " + at(0), two + " " + at(0)}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	if u := ask("&sandbox=" + two + "&by=day"); len(u.Items) != 1 || u.Items[0].SandboxID != "" || !u.Items[0].Start.Equal(hour.Truncate(24*time.Hour)) {
		t.Errorf("%+v", u.Items)
	}

	// In pages.
	var pages []proto.UsageItem
	cursor := ""
	for {
		rec := s.adm("GET", "/admin/v1/usage?from="+at(-30)+"&to="+at(1)+"&by=sandbox&by=hour&limit=1&cursor="+cursor, "")
		var u proto.Usage
		if err := json.Unmarshal(rec.Body.Bytes(), &u); err != nil || len(u.Items) != 1 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		pages = append(pages, u.Items...)
		if cursor = rec.Header().Get(proto.HeaderNextCursor); cursor == "" {
			break
		}
	}
	if len(pages) != 4 || pages[3].OwnerID != "b" {
		t.Errorf("%+v", pages)
	}

	for _, bad := range []string{"", "from=" + at(0), "from=" + at(0) + "&to=" + at(0), "from=" + at(1) + "&to=" + at(0), "from=2027-01-01T00:30:00Z&to=2027-01-02T00:00:00Z",
		"from=2026-01-01T00:00:00Z&to=2027-01-02T01:00:00Z", "from=2027-01-01&to=2027-01-02",
		"from=" + at(-1) + "&to=" + at(0) + "&by=week", "from=" + at(-1) + "&to=" + at(0) + "&by=hour&by=day", "from=" + at(-1) + "&to=" + at(0) + "&owner=",
		"from=" + at(-1) + "&to=" + at(0) + "&limit=0", "from=" + at(-1) + "&to=" + at(0) + "&cursor=x"} {
		s.admCode(400, "invalid_request", "GET", "/admin/v1/usage?"+bad, "")
	}

	// It stays when the sandbox is gone, until the history is pruned.
	s.want(204, "b", "DELETE", "/v1/sandboxes/"+theirs, "")
	if u := ask("&owner=b"); len(u.Items) != 1 {
		t.Errorf("%+v", u)
	}
	if err := st.AddUsage(t.Context(), store.UsageSource{Name: "n1/x"}, []store.UsageTotal{{SandboxID: one, Hour: hour.Add(-200 * time.Hour), Used: store.Used{ActiveMs: 5}}}, hour.Add(-200*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PruneHistory(t.Context(), hour.Add(-100*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if e := admIn[apiErrorBody](s, 400, "GET", "/admin/v1/usage?from="+at(-101)+"&to="+at(0), ""); !strings.Contains(e.Error, at(-100)) {
		t.Errorf("%+v", e)
	}

	if info := admIn[proto.AdminInfo](s, 200, "GET", "/admin/v1", ""); info.UsageGraceSec != 86400 {
		t.Errorf("%+v", info)
	}
}

// While the store is away the node is alive, and has to say it again.
func TestUsageThatIsNotStored(t *testing.T) {
	st := store.NewMemory()
	s, _ := ownerServer(t, noUsageStore{st}, false, nil)
	id := s.make("a", `{}`)
	if s.beat("x", proto.UsageTotal{SandboxID: id, Hour: time.Now(), ActiveMs: 5}) {
		t.Fatal("taken")
	}
	if n, err := st.GetNode(t.Context(), "n1"); err != nil || time.Since(n.LastHeartbeat) > time.Minute || !nodeCan(n, proto.NodeFeatureUsage) {
		t.Fatalf("%+v %v", n, err)
	}
}

func TestUsageOfAnOldNode(t *testing.T) {
	st := store.NewMemory()
	s, _ := ownerServer(t, st, true, nil)
	id := s.make("a", `{}`)
	if u := s.sandbox("a", id).Usage; u != nil {
		t.Errorf("nobody counts it, but it has %+v", u)
	}
	n, err := st.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	n.Sandboxes = 1
	if err := st.UpsertNode(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if u := admIn[proto.Usage](s, 200, "GET", "/admin/v1/usage?from=2027-01-01T00:00:00Z&to=2027-01-02T00:00:00Z", ""); !slices.Equal(u.UnmeteredIDs, []string{"n1"}) {
		t.Errorf("%+v", u)
	}
}

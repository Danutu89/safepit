package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// ownerNode is a policyNode that also saves snapshots, resizes, and knows what a
// suspension is unless it is old.
type ownerNode struct {
	*policyNode
	old bool

	mu     sync.Mutex
	size   map[string]*proto.Size
	next   map[string]*proto.Size
	state  map[string]string
	why    map[string]string // pause_reason
	asked  []string          // what it was told about suspensions
	saved  proto.NodeSnapshot
	states map[string]string // see proto.HeldSandboxes
}

func (n *ownerNode) view(id string) proto.NodeSandbox {
	state := n.state[id]
	if state == "" {
		state = proto.StateRunning
	}
	return proto.NodeSandbox{ID: id, State: state, Runtime: "local", PauseReason: n.why[id], Size: n.size[id], NextSize: n.next[id]}
}

func (n *ownerNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	path, _ := strings.CutPrefix(r.URL.Path, "/internal/v1/sandboxes/")
	id, op, _ := strings.Cut(path, "/")
	pause := func(why string) {
		n.state[id], n.why[id] = proto.StatePaused, why
		n.asked = append(n.asked, r.Method+" "+op+" "+id)
		writeJSON(w, http.StatusOK, n.view(id))
	}
	switch {
	case r.URL.Path == "/internal/v1/held":
		ids := []string{}
		for id := range n.states {
			ids = append(ids, id)
		}
		writeJSON(w, http.StatusOK, proto.HeldSandboxes{SandboxIDs: &ids, States: n.states})
	case strings.HasSuffix(r.URL.Path, "/snapshots"), strings.HasSuffix(r.URL.Path, "/import"), op == "save":
		if r.Method == http.MethodDelete {
			n.asked = append(n.asked, "delete files")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, n.saved)
	case op == "suspension" && n.old:
		http.NotFound(w, r)
	case op == "suspension" && r.Method == http.MethodPut:
		pause(proto.PausedBySuspension)
	case op == "suspension":
		pause(proto.PausedByIdle)
	case op == "pause":
		pause(proto.PausedByUser)
	case op == "resume":
		n.state[id], n.why[id] = proto.StateRunning, ""
		n.asked = append(n.asked, r.Method+" "+op+" "+id)
		writeJSON(w, http.StatusOK, n.view(id))
	case op == "" && (r.Method == http.MethodGet || r.Method == http.MethodPatch), op == "rebuild", op == "restore" && r.Method == http.MethodPost:
		writeJSON(w, http.StatusOK, n.view(id))
	default:
		n.policyNode.ServeHTTP(w, r)
	}
}

func (n *ownerNode) told() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := slices.Clone(n.asked)
	slices.Sort(out)
	return out
}

func ownerServer(t *testing.T, st store.Store, old bool, mod func(*Config)) (*testServer, *ownerNode) {
	t.Helper()
	s, inner := policyServer(t, st, func(c *Config) {
		c.OwnerCheck = 20 * time.Millisecond
		if mod != nil {
			mod(c)
		}
	})
	n := &ownerNode{policyNode: inner, old: old, size: map[string]*proto.Size{}, next: map[string]*proto.Size{}, state: map[string]string{}, why: map[string]string{}}
	ts := httptest.NewServer(n)
	t.Cleanup(ts.Close)
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))
	row, err := st.GetNode(t.Context(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	if row.Features = storedFeatures(proto.NodeFeatures); old {
		row.Features = ""
	}
	row.TokenHash = store.HashKey("tok") // else the reconcile loop drops the node
	if err := st.UpsertNode(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	s.addAdmin()
	return s, n
}

// refused is the error of a call that has to fail with code.
func (s *testServer) refused(status int, code, key, method, path, body string) apiErrorBody {
	s.t.Helper()
	var e apiErrorBody
	if err := json.Unmarshal([]byte(s.want(status, key, method, path, body)), &e); err != nil || e.Code != code {
		s.t.Fatalf("%s %s %s: %+v (%v), want %s", method, path, body, e, err, code)
	}
	return e
}

func until(t testing.TB, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("still not: " + what)
		}
	}
}

func TestAdminOwners(t *testing.T) {
	s, _ := ownerServer(t, store.NewMemory(), false, nil)
	s.make("a", `{}`)

	// "a" and "b" have only keys, and are there all the same.
	a := admIn[proto.Owner](s, 200, "GET", "/admin/v1/owners/a", "")
	if a.InUse == nil || a.InUse.Sandboxes != 1 || a.Suspension != nil || a.Default != nil || a.CreatedAt.IsZero() {
		t.Fatalf("%+v", a)
	}
	s.admCode(404, "not_found", "GET", "/admin/v1/owners/nobody", "")
	s.admCode(404, "not_found", "DELETE", "/admin/v1/owners/nobody/suspension", "")

	set := admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/new", `{"limits":{"max_sandboxes":5,"max_disk_mib_per_sandbox":-1}}`)
	if *set.Limits.MaxSandboxes != 5 || *set.Limits.MaxDiskMiBPerSandbox != -1 || set.Limits.MaxStorageMiB != nil {
		t.Fatalf("%+v", set.Limits)
	}
	set = admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/new", `{"default":{"template":"docker"}}`)
	if set.Limits.MaxSandboxes == nil || set.Default == nil || set.Default.Template != "docker" {
		t.Fatalf("a new default changed the limits: %+v", set)
	}
	set = admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/new", `{"limits":{},"default":{}}`)
	if set.Limits != (proto.OwnerLimits{}) || set.Default != nil {
		t.Fatalf("%+v", set)
	}
	for body, code := range map[string]int{
		`{}`:                                             400,
		`{"limits":{"max_sandboxes":-2}}`:                400,
		`{"limits":{"max_vcpus_per_sandbox":0}}`:         400,
		`{"limits":{"max_disk_mib_per_sandbox":1}}`:      400,
		`{"limits":{"max_pets":1}}`:                      400,
		`{"default":{"template":"none"}}`:                400,
		`{"default":{"template":"base","snapshot":"x"}}`: 400,
		`{"default":{"snapshot":"none"}}`:                404,
	} {
		if rec := s.adm("PATCH", "/admin/v1/owners/new", body); rec.Code != code {
			t.Errorf("%s: %d %s, want %d", body, rec.Code, rec.Body, code)
		}
	}
	s.admCode(400, "invalid_request", "PATCH", "/admin/v1/owners/%20x", `{"limits":{}}`)
	for _, body := range []string{`{}`, `{"reason":" "}`, `{"reason":"a\nb"}`, `{"reason":"` + strings.Repeat("x", 501) + `"}`} {
		s.admCode(400, "invalid_request", "PUT", "/admin/v1/owners/new/suspension", body)
	}

	admIn[proto.Owner](s, 200, "PUT", "/admin/v1/owners/new/suspension", `{"reason":"r"}`)
	ids := func(query string) (ids []string, next string) {
		t.Helper()
		rec := s.adm("GET", "/admin/v1/owners"+query, "")
		var l []proto.Owner
		if err := json.Unmarshal(rec.Body.Bytes(), &l); err != nil || rec.Code != 200 {
			t.Fatalf("%s: %d %s", query, rec.Code, rec.Body)
		}
		for _, o := range l {
			ids = append(ids, o.ID)
			if o.InUse != nil {
				t.Errorf("the list has in_use: %s", rec.Body)
			}
		}
		return ids, rec.Header().Get(proto.HeaderNextCursor)
	}
	if got, next := ids(""); !slices.Equal(got, []string{"a", "b", "new"}) || next != "" {
		t.Errorf("%v %q", got, next)
	}
	got, next := ids("?limit=2")
	rest, end := ids("?limit=2&cursor=" + next)
	if !slices.Equal(got, []string{"a", "b"}) || !slices.Equal(rest, []string{"new"}) || end != "" {
		t.Errorf("pages %v and %v, then %q", got, rest, end)
	}
	if got, _ := ids("?suspended=true"); !slices.Equal(got, []string{"new"}) {
		t.Errorf("suspended: %v", got)
	}
	if got, _ := ids("?suspended=false"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("not suspended: %v", got)
	}
	for _, bad := range []string{"?limit=0", "?limit=x", "?cursor=*", "?suspended=maybe"} {
		s.admCode(400, "invalid_request", "GET", "/admin/v1/owners"+bad, "")
	}
}

// The limits hold on whatever makes or grows a sandbox, whichever way it came.
func TestOwnerLimits(t *testing.T) {
	s, n := ownerServer(t, store.NewMemory(), false, nil)
	set := func(limits string) {
		t.Helper()
		admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/a", `{"limits":`+limits+`}`)
	}
	old := s.make("a", `{"vcpus":4,"memory_mib":8192}`) // from before the limits
	n.size[old] = &proto.Size{VCPUs: 4, MemoryMiB: 8192, DiskMiB: 4096}
	set(`{"max_sandboxes":2,"max_vcpus_per_sandbox":2,"max_memory_mib_per_sandbox":1024,"max_disk_mib_per_sandbox":5120}`)

	over := func(e apiErrorBody, name string, most, asked int64) {
		t.Helper()
		if e.Limit == nil || e.Limit.Name != name || e.Limit.Max != most || e.Limit.Asked != asked || e.Retryable != (e.Code == proto.CodeQuotaExceeded) {
			t.Errorf("%+v %+v, want %s %d %d", e, e.Limit, name, most, asked)
		}
	}
	over(s.refused(403, proto.CodeLimitExceeded, "a", "POST", "/v1/sandboxes", `{"vcpus":3}`), store.LimitVCPUs, 2, 3)
	over(s.refused(403, proto.CodeLimitExceeded, "a", "POST", "/v1/sandboxes", `{"memory_mib":2048}`), store.LimitMemory, 1024, 2048)
	over(s.refused(403, proto.CodeLimitExceeded, "a", "POST", "/v1/sandboxes", `{"disk_mib":10240}`), store.LimitDisk, 5120, 10240)
	over(admIn[apiErrorBody](s, 403, "POST", "/v1/sandboxes", `{"vcpus":3}`, proto.HeaderOwner+": a"), store.LimitVCPUs, 2, 3)
	if text, failed := s.tool("a", "/mcp", "fork_sandbox", `{"sandbox_id":"`+old+`"}`); !failed || !strings.Contains(text, "vCPUs") {
		t.Errorf("a fork over MCP: %s", text)
	}
	// Not lowered in silence, but what is left out is what fits: docker is
	// larger by itself.
	small := s.make("a", `{"template":"docker"}`)
	if got := n.last; got.VCPUs != 2 || got.MemoryMiB != 1024 || got.DiskMiB != 5120 {
		t.Errorf("sizes that were left out: %+v", got)
	}
	n.size[small] = &proto.Size{VCPUs: 2, MemoryMiB: 1024, DiskMiB: 5120}
	e := s.refused(429, proto.CodeQuotaExceeded, "a", "POST", "/v1/sandboxes", `{}`)
	over(e, store.LimitSandboxes, 2, 0)
	if e.Limit.Used != 2 {
		t.Errorf("%+v", e.Limit)
	}
	s.make("b", `{"vcpus":8}`) // of another owner

	// A burst is not part of the size, but the limit is for it as well.
	over(s.refused(403, proto.CodeLimitExceeded, "a", "POST", "/v1/sandboxes", `{"vcpus":1,"burst_vcpus":3}`), store.LimitVCPUs, 2, 3)
	for _, v := range []string{"-1", "33"} {
		s.want(400, "b", "POST", "/v1/sandboxes", `{"burst_vcpus":`+v+`}`)
	}
	s.make("b", `{"vcpus":1,"burst_vcpus":8}`)
	if got := n.last; got.VCPUs != 1 || got.BurstVCPUs != 8 {
		t.Errorf("the node was asked for %+v", got)
	}

	// The larger one goes on, but nothing new comes of it until it fits.
	at := "/v1/sandboxes/" + old
	s.want(200, "a", "GET", at, "")
	over(s.refused(403, proto.CodeLimitExceeded, "a", "POST", at+"/fork", ""), store.LimitVCPUs, 2, 4)
	over(s.refused(403, proto.CodeLimitExceeded, "a", "POST", at+"/fork", `{"count":2}`), store.LimitVCPUs, 2, 4)
	over(s.refused(403, proto.CodeLimitExceeded, "a", "POST", at+"/rebuild", ""), store.LimitVCPUs, 2, 4)
	over(s.refused(403, proto.CodeLimitExceeded, "a", "PATCH", at, `{"vcpus":5}`), store.LimitVCPUs, 2, 5)
	s.want(200, "a", "PATCH", at, `{"vcpus":3}`) // shrinks, though it is still over
	s.want(200, "a", "PATCH", at, `{"vcpus":4}`) // stays
	n.mu.Lock()
	n.next[old] = &proto.Size{VCPUs: 2, MemoryMiB: 1024, DiskMiB: 4096}
	n.mu.Unlock()
	s.want(202, "a", "POST", at+"/rebuild", "") // it starts with the next size
	// Copies count together.
	set(`{"max_sandboxes":3,"max_vcpus_per_sandbox":2}`)
	over(s.refused(429, proto.CodeQuotaExceeded, "a", "POST", "/v1/sandboxes/"+small+"/fork", `{"count":2}`), store.LimitSandboxes, 3, 0)

	// No limit of the owner wins over the one of the server.
	set(`{"max_sandboxes":0}`)
	s.refused(429, proto.CodeQuotaExceeded, "a", "POST", "/v1/sandboxes", `{}`)

	// The owner's clients see them.
	set(`{"max_sandboxes":7}`)
	me := decode[proto.Me](t, s.want(200, "a", "GET", "/v1/me", ""))
	if *me.Owner.Limits.MaxSandboxes != 7 || me.Owner.InUse.Sandboxes != 2 {
		t.Errorf("%+v", me.Owner)
	}
}

// Nobody knows the size of a sandbox from before sizes were kept, on a node that
// doesn't tell: only a limit makes that matter.
func TestOwnerLimitWithoutASize(t *testing.T) {
	st := store.NewMemory()
	s, _ := ownerServer(t, st, true, nil)
	s.addSandbox("sbold", "a")
	s.want(201, "a", "POST", "/v1/sandboxes/sbold/fork", "")
	admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/a", `{"limits":{"max_sandboxes":9}}`)
	s.want(201, "a", "POST", "/v1/sandboxes/sbold/fork", "")
	admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/a", `{"limits":{"max_vcpus_per_sandbox":9}}`)
	for path, body := range map[string]string{"POST /fork": "", "POST /rebuild": "", "PATCH ": `{"vcpus":1}`} {
		method, path, _ := strings.Cut(path, " ")
		s.refused(409, proto.CodeNodeTooOld, "a", method, "/v1/sandboxes/sbold"+path, body)
	}
}

func TestOwnerStorage(t *testing.T) {
	s, n := ownerServer(t, store.NewMemory(), false, nil)
	id := s.make("a", `{}`)
	n.saved = proto.NodeSnapshot{Runtime: "local", RootOnly: true, SizeBytes: 6 << 20, VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096}
	admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/a", `{"limits":{"max_storage_mib":10}}`)
	save := "/v1/sandboxes/" + id + "/snapshots"
	s.want(201, "a", "POST", save, `{"name":"one"}`)
	e := s.refused(429, proto.CodeQuotaExceeded, "a", "POST", save, `{"name":"two"}`)
	if l := e.Limit; l.Name != store.LimitStorage || l.Max != 10 || l.Used != 6 || l.Asked != 6 {
		t.Errorf("%+v", l)
	}
	// It didn't fit: the record says why, and its files are gone.
	two := decode[proto.Snapshot](t, s.want(200, "a", "GET", "/v1/snapshots/two", ""))
	if two.State != proto.SnapshotError || two.Error != e.Error || !slices.Contains(n.told(), "delete files") {
		t.Errorf("%+v, the node was told %v", two, n.told())
	}
	// What sleeps counts as its node says.
	s.noteStored(t.Context(), "n1", map[string]int64{id: 5 << 20})
	for _, call := range [][2]string{{save, `{"name":"three"}`}, {"/v1/sandboxes", `{}`}, {"/v1/sandboxes/" + id + "/fork", ``}, {"/v1/snapshots/import", `{"image":"alpine","name":"i"}`}} {
		if e := s.refused(429, proto.CodeQuotaExceeded, "a", "POST", call[0], call[1]); e.Limit.Used != 11 {
			t.Errorf("%s: %+v", call[0], e.Limit)
		}
	}
	me := decode[proto.Me](t, s.want(200, "a", "GET", "/v1/me", ""))
	if u := me.Owner.InUse; u.SnapshotBytes != 6<<20 || u.AsleepBytes != 5<<20 {
		t.Errorf("%+v", u)
	}
	s.noteStored(t.Context(), "n1", nil)                // an older node says nothing
	s.noteStored(t.Context(), "n1", map[string]int64{}) // it woke
	s.make("a", `{}`)
}

func TestDefaultOfAnOwner(t *testing.T) {
	s, n := ownerServer(t, store.NewMemory(), false, nil)
	s.addKey("limited", &proto.KeyPolicy{}, "")
	id := s.make("a", `{}`)
	n.saved = proto.NodeSnapshot{Runtime: "local", RootOnly: true, SizeBytes: 1, VCPUs: 1, MemoryMiB: 512, DiskMiB: 6000}
	sn := s.save("a", id, "team")
	set := func(d string) {
		t.Helper()
		admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/a", `{"default":`+d+`}`)
	}
	started := func(key, body, template, snapshot string) {
		t.Helper()
		sb := decode[proto.Sandbox](t, s.want(201, key, "POST", "/v1/sandboxes", body))
		row, err := s.cfg.Store.GetSandbox(t.Context(), sb.ID)
		if err != nil || row.TemplateID != template || row.FromSnapshot != snapshot {
			t.Errorf("%s with %s started from %q and %q, want %q and %q", key, body, row.TemplateID, row.FromSnapshot, template, snapshot)
		}
	}
	set(`{"template":"docker"}`)
	started("a", `{}`, "docker", "")
	started("a", `{"template":"base"}`, "base", "")
	started("b", `{}`, "base", "")
	if text, failed := s.tool("a", "/mcp", "create_sandbox", `{}`); failed || !strings.Contains(text, `"docker"`) {
		t.Errorf("over MCP: %s", text)
	}

	set(`{"snapshot":"team"}`)
	if d := admIn[proto.Owner](s, 200, "GET", "/admin/v1/owners/a", "").Default; d.Snapshot != sn.ID {
		t.Errorf("kept as %+v, want its id", d)
	}
	started("a", `{}`, "base", sn.ID)
	started("a", `{"template":"docker"}`, "docker", "")
	// Its owner chose it for everybody, though this key can't see it.
	s.want(404, "limited", "GET", "/v1/snapshots/team", "")
	s.refused(404, "not_found", "limited", "POST", "/v1/sandboxes", `{"snapshot":"team"}`)
	started("limited", `{}`, "base", sn.ID)
	s.refused(409, "conflict", "a", "POST", "/v1/sandboxes", `{"agent_auth":["claude"]}`)

	s.refused(409, proto.CodeDefaultSnapshot, "a", "DELETE", "/v1/snapshots/team", "")
	if err := s.cfg.Store.DeleteSnapshot(t.Context(), sn.ID); err != nil { // all the same
		t.Fatal(err)
	}
	s.refused(409, proto.CodeDefaultMissing, "a", "POST", "/v1/sandboxes", `{}`)
	started("a", `{"template":"base"}`, "base", "")
	set(`{}`)
	started("a", `{}`, "base", "")
}

// The size of a default is for what a request leaves out, and never over the
// limit of the owner.
func TestSizeOfTheDefault(t *testing.T) {
	s, n := ownerServer(t, store.NewMemory(), false, nil)
	id := s.make("a", `{}`)
	n.saved = proto.NodeSnapshot{Runtime: "local", RootOnly: true, SizeBytes: 1, VCPUs: 1, MemoryMiB: 512, DiskMiB: 6000}
	s.want(201, "a", "POST", "/v1/sandboxes/"+id+"/snapshots", `{"name":"files","root_only":true}`)
	n.saved.RootOnly = false
	s.save("a", id, "memory")
	owner := func(body string) proto.Owner {
		t.Helper()
		return admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/a", body)
	}
	size := func(body string, want proto.Size) {
		t.Helper()
		if got := s.sandbox("a", s.make("a", body)).Size; got == nil || *got != want {
			t.Errorf("%s: %+v, want %+v", body, got, want)
		}
	}
	if d := owner(`{"default":{"template":"docker","vcpus":3,"memory_mib":3000,"disk_mib":30000}}`).Default; *d != (proto.OwnerDefault{Template: "docker", VCPUs: 3, MemoryMiB: 3000, DiskMiB: 30000}) {
		t.Errorf("%+v", d)
	}
	size(`{}`, proto.Size{VCPUs: 3, MemoryMiB: 3000, DiskMiB: 30000})
	size(`{"memory_mib":700}`, proto.Size{VCPUs: 3, MemoryMiB: 700, DiskMiB: 30000})
	size(`{"template":"base"}`, proto.Size{VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096})
	size(`{"snapshot":"files"}`, proto.Size{VCPUs: 1, MemoryMiB: 512, DiskMiB: 6000})
	owner(`{"limits":{"max_vcpus_per_sandbox":2,"max_memory_mib_per_sandbox":2000,"max_disk_mib_per_sandbox":7000}}`)
	size(`{}`, proto.Size{VCPUs: 2, MemoryMiB: 2000, DiskMiB: 7000})
	s.refused(403, proto.CodeLimitExceeded, "a", "POST", "/v1/sandboxes", `{"vcpus":3}`)

	owner(`{"default":{"snapshot":"files","vcpus":2,"disk_mib":6500}}`)
	size(`{}`, proto.Size{VCPUs: 2, MemoryMiB: 512, DiskMiB: 6500})
	owner(`{"limits":{"max_disk_mib_per_sandbox":5000}}`) // less than its files need
	s.refused(403, proto.CodeLimitExceeded, "a", "POST", "/v1/sandboxes", `{}`)

	for _, bad := range []string{`{"vcpus":2}`, `{"snapshot":"memory","vcpus":2}`, `{"snapshot":"files","disk_mib":5999}`,
		`{"template":"base","vcpus":33}`, `{"template":"base","memory_mib":1}`, `{"template":"base","disk_mib":-1}`} {
		s.admCode(400, "invalid_request", "PATCH", "/admin/v1/owners/a", `{"default":`+bad+`}`)
	}
	owner(`{"limits":{},"default":{"snapshot":"memory"}}`)
	size(`{}`, proto.Size{VCPUs: 1, MemoryMiB: 512, DiskMiB: 6000})
}

func TestSizeOfAnImport(t *testing.T) {
	s, n := ownerServer(t, store.NewMemory(), false, nil)
	n.saved = proto.NodeSnapshot{Runtime: "local", RootOnly: true, SizeBytes: 1, VCPUs: 1, MemoryMiB: 512, DiskMiB: 1500}
	admIn[proto.Owner](s, 200, "PATCH", "/admin/v1/owners/a", `{"limits":{"max_vcpus_per_sandbox":4,"max_disk_mib_per_sandbox":9000}}`)
	const path = "/v1/snapshots/import"
	done := func(body, name string) proto.Snapshot {
		t.Helper()
		sn := decode[proto.Snapshot](t, s.want(202, "a", "POST", path, body))
		if !sn.RootOnly || sn.State != proto.SnapshotCreating {
			t.Errorf("at first: %+v", sn)
		}
		until(t, "imported", func() bool {
			sn = decode[proto.Snapshot](t, s.want(200, "a", "GET", "/v1/snapshots/"+name, ""))
			return sn.State != proto.SnapshotCreating
		})
		return sn
	}
	size := func(body string, want proto.Size) {
		t.Helper()
		if got := s.sandbox("a", s.make("a", body)).Size; got == nil || *got != want {
			t.Errorf("%s: %+v, want %+v", body, got, want)
		}
	}
	sn := done(`{"image":"alpine","name":"i","vcpus":3,"memory_mib":2048,"disk_mib":2000}`, "i")
	if sn.State != proto.SnapshotReady || sn.VCPUs != 3 || sn.MemoryMiB != 2048 || sn.DiskMiB != 2000 {
		t.Errorf("%+v", sn)
	}
	size(`{"snapshot":"i"}`, proto.Size{VCPUs: 3, MemoryMiB: 2048, DiskMiB: 2000})
	size(`{"snapshot":"i","vcpus":1,"disk_mib":1500}`, proto.Size{VCPUs: 1, MemoryMiB: 2048, DiskMiB: 1500})
	s.refused(400, "invalid_request", "a", "POST", "/v1/sandboxes", `{"snapshot":"i","disk_mib":1499}`)
	done(`{"image":"alpine","name":"plain"}`, "plain")
	size(`{"snapshot":"plain"}`, proto.Size{VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096}) // as before
	if sn := done(`{"image":"alpine","name":"small","disk_mib":1000}`, "small"); sn.State != proto.SnapshotError || !strings.Contains(sn.Error, "1500") {
		t.Errorf("%+v", sn)
	}
	for _, over := range []string{`"vcpus":5`, `"disk_mib":9001`} {
		s.refused(403, proto.CodeLimitExceeded, "a", "POST", path, `{"image":"alpine","name":"x",`+over+`}`)
	}
	for _, bad := range []string{`"vcpus":-1`, `"vcpus":33`, `"memory_mib":127`, `"disk_mib":127`} {
		s.refused(400, "invalid_request", "a", "POST", path, `{"image":"alpine","name":"x",`+bad+`}`)
	}
}

// What a sandbox was made with is for those who see all of the owner's.
func TestSandboxSaysWhatItWasMadeWith(t *testing.T) {
	s, n := ownerServer(t, store.NewMemory(), true, nil)
	s.addKey("limited", &proto.KeyPolicy{}, "")
	n.saved = proto.NodeSnapshot{Runtime: "local", RootOnly: true, SizeBytes: 1, VCPUs: 1, MemoryMiB: 512, DiskMiB: 6000}
	source := s.make("a", `{"vcpus":2}`)
	sn := s.save("a", source, "sn")
	from := s.make("limited", `{}`)
	copied := s.fork("a", from).ID
	started := s.make("a", `{"snapshot":"sn"}`)
	theirs := admIn[proto.Sandbox](s, 201, "POST", "/v1/sandboxes", `{}`, proto.HeaderOwner+": a").ID

	want := map[string]proto.Sandbox{
		source:  {KeyID: s.keyID("a"), Size: &proto.Size{VCPUs: 2, MemoryMiB: 512, DiskMiB: 4096}},
		from:    {KeyID: "keylimited", Size: &proto.Size{VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096}},
		copied:  {KeyID: s.keyID("a"), ParentID: from, Size: &proto.Size{VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096}},
		started: {KeyID: s.keyID("a"), Snapshot: sn.ID, Size: &proto.Size{VCPUs: 1, MemoryMiB: 512, DiskMiB: 6000}},
		theirs:  {Size: &proto.Size{VCPUs: 1, MemoryMiB: 512, DiskMiB: 4096}},
	}
	check := func(who string, l []proto.Sandbox, whole bool) {
		t.Helper()
		for _, sb := range l {
			w := want[sb.ID]
			if !whole {
				w.KeyID, w.ParentID, w.Snapshot = "", "", ""
			}
			if sb.KeyID != w.KeyID || sb.ParentID != w.ParentID || sb.Snapshot != w.Snapshot || sb.Size == nil || *sb.Size != *w.Size {
				t.Errorf("%s: %s is %+v %+v, want %+v %+v", who, sb.ID, sb, sb.Size, w, w.Size)
			}
		}
	}
	all := decode[[]proto.Sandbox](t, s.want(200, "a", "GET", "/v1/sandboxes", ""))
	if len(all) != len(want) {
		t.Fatalf("%d sandboxes", len(all))
	}
	check("a list", all, true)
	check("the admin's list", admIn[[]proto.Sandbox](s, 200, "GET", "/v1/sandboxes", "", proto.HeaderOwner+": a"), true)
	check("a restricted key's list", decode[[]proto.Sandbox](t, s.want(200, "limited", "GET", "/v1/sandboxes", "")), false)
	check("a GET", []proto.Sandbox{s.sandbox("a", copied)}, true)
	check("a restricted key's GET", []proto.Sandbox{s.sandbox("limited", from)}, false)
}

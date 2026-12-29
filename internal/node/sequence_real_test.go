//go:build linux

package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// Random operations on a node with a real gVisor, several sandboxes at a time.
// Every life of the node is a process of its own, that ends by Close or by kill
// -9 at any moment. A journal says what it was doing: the next life compares
// what it finds with it. SAFEPIT_TEST_GVISOR_TEMPLATES as in TestRealGVisorEgress.
//
//	node.test -test.run TestRealGVisorSequences -seq.time 10m
//	node.test -test.run TestRealGVisorSequences -seq.seed 123
//
// The operations of a seed are always the same; what they meet is not.

const (
	seqDirEnv   = "SAFEPIT_TEST_SEQ_DIR"
	seqLifeEnv  = "SAFEPIT_TEST_SEQ_LIFE" // seed, life and how: calm, faults or last
	realRounds  = 12
	journalName = "journal"
)

// seqEntry is a line of the journal. An operation without its end was cut.
type seqEntry struct {
	N      int      `json:"n"` // of the operation, in its life
	End    bool     `json:"end,omitempty"`
	Op     string   `json:"op"`
	ID     string   `json:"id,omitempty"`
	Other  string   `json:"other,omitempty"`
	Tag    string   `json:"tag,omitempty"`
	Err    string   `json:"err,omitempty"`
	State  string   `json:"state,omitempty"` // of ID after it; empty: not there
	Files  []string `json:"files,omitempty"` // read
	Policy string   `json:"policy,omitempty"`
}

// realSafepit is what the journal says of a sandbox.
type realSandbox struct {
	sure       bool // it was made, and nobody asked to destroy it
	hibernated bool // so it outlives the process
	acked      map[string]bool
	maybe      map[string]bool
	secret     string
	policies   map[string]bool // tags of those it may have
}

func (m *realSandbox) clone() *realSandbox {
	c := *m
	c.acked, c.maybe, c.policies = maps.Clone(m.acked), maps.Clone(m.maybe), maps.Clone(m.policies)
	return &c
}

// realModel folds a journal.
type realModel map[string]*realSandbox

func (m realModel) add(e seqEntry) {
	s := m[e.ID]
	if !e.End {
		switch e.Op {
		case "create":
			if s == nil {
				m[e.ID] = &realSandbox{acked: map[string]bool{}, maybe: map[string]bool{}, secret: e.Tag, policies: map[string]bool{e.Tag: true}}
			}
		case "fork":
			if s != nil && m[e.Other] == nil {
				f := s.clone()
				f.sure, f.hibernated = false, false
				m[e.Other] = f
			}
		case "write", "read", "resume":
			if s != nil {
				s.hibernated = false
				if e.Op == "write" {
					s.maybe[e.Tag] = true
				}
			}
		case "egress":
			if s != nil {
				s.policies[e.Tag] = true
			}
		case "destroy":
			if s != nil {
				s.sure, s.hibernated = false, false
			}
		}
		return
	}
	made := func(id string) {
		if s := m[id]; s != nil && !s.sure {
			if s.sure = e.Err == ""; !s.sure {
				delete(m, id)
			}
		}
	}
	switch e.Op {
	case "create":
		made(e.ID)
	case "fork":
		made(e.Other)
	case "write":
		if s != nil && e.Err == "" {
			delete(s.maybe, e.Tag)
			s.acked[e.Tag] = true
		}
	case "read":
		if s != nil && e.Err == "" {
			s.maybe, s.acked = map[string]bool{}, map[string]bool{}
			for _, f := range e.Files {
				s.acked[f] = true
			}
			s.policies = map[string]bool{e.Policy: true}
		}
	case "egress":
		if s != nil {
			if e.Err == "" {
				s.policies = map[string]bool{e.Tag: true}
			} else {
				delete(s.policies, e.Tag)
			}
		}
	case "destroy":
		delete(m, e.ID)
	}
	if s := m[e.ID]; s != nil {
		s.hibernated = e.State == proto.StateHibernated
	}
}

// stepFaults makes the steps of a real runtime fail.
type stepFaults struct {
	runtime.Runtime
	runtime.EgressBinder
	mu   sync.Mutex
	plan map[string]faultKind // for the next step of a sandbox
}

// step runs f. Only a step that may be repeated can fail after its effect.
func (r *stepFaults) step(id string, again bool, f func() error) error {
	r.mu.Lock()
	k := r.plan[id]
	delete(r.plan, id)
	r.mu.Unlock()
	if k == failBefore || k == failAfter && !again {
		return errInjected
	}
	err := f()
	if k == failAfter {
		err = errors.Join(err, errInjected)
	}
	return err
}

// start is step for Create and Restore, which on failure also remove what
// EgressListen made. Only the runtime can do that, so it is the one that fails:
// its caller is gone.
func (r *stepFaults) start(ctx context.Context, id string, f func(context.Context) error) error {
	r.mu.Lock()
	k := r.plan[id]
	delete(r.plan, id)
	r.mu.Unlock()
	if k != failBefore && k != failAfter {
		return f(ctx)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return errors.Join(errInjected, f(ctx))
}

func (r *stepFaults) Create(ctx context.Context, spec runtime.Spec) (in *runtime.Instance, err error) {
	err = r.start(ctx, spec.ID, func(ctx context.Context) (err error) { in, err = r.Runtime.Create(ctx, spec); return })
	return in, err
}

func (r *stepFaults) Restore(ctx context.Context, spec runtime.Spec, st snapshot.SnapshotStore, m *snapshot.Manifest) (in *runtime.Instance, err error) {
	err = r.start(ctx, spec.ID, func(ctx context.Context) (err error) { in, err = r.Runtime.Restore(ctx, spec, st, m); return })
	return in, err
}

func (r *stepFaults) Snapshot(ctx context.Context, id string, st snapshot.SnapshotStore, prefix string) (m *snapshot.Manifest, err error) {
	err = r.step(id, true, func() (err error) { m, err = r.Runtime.Snapshot(ctx, id, st, prefix); return })
	return m, err
}

func (r *stepFaults) Pause(ctx context.Context, id string) error {
	return r.step(id, false, func() error { return r.Runtime.Pause(ctx, id) })
}

func (r *stepFaults) Resume(ctx context.Context, id string) error {
	return r.step(id, false, func() error { return r.Runtime.Resume(ctx, id) })
}

func (r *stepFaults) Destroy(ctx context.Context, id string) error {
	return r.step(id, true, func() error { return r.Runtime.Destroy(ctx, id) })
}

type realLife struct {
	t       *testing.T
	dir     string
	n       *Node
	rt      *stepFaults
	up      string // answers with the credential that it got
	upCAs   *x509.CertPool
	mu      sync.Mutex
	journal *os.File
	model   realModel
	last    int
}

func (l *realLife) write(e seqEntry) {
	b, err := json.Marshal(e)
	if err == nil {
		_, err = l.journal.Write(append(b, '\n'))
	}
	if err != nil {
		l.t.Errorf("journal: %v", err)
	}
	l.model.add(e)
}

func backwards(s string) string {
	b := []byte(s)
	slices.Reverse(b)
	return string(b)
}

func (l *realLife) policy(tag string) *proto.EgressPolicy {
	return &proto.EgressPolicy{
		AllowDomains: []string{"127.0.0.1"}, InterceptTLS: true, BlockPrivate: new(bool),
		Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "X-Key", Value: "cred-" + tag}},
	}
}

func (l *realLife) guest(ctx context.Context, method, id, path, body string) (string, error) {
	r := httptest.NewRequest(method, "/internal/v1/sandboxes/"+id+"/guest"+path, strings.NewReader(body)).WithContext(ctx)
	w := httptest.NewRecorder()
	l.n.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		return "", fmt.Errorf("status %d: %s", w.Code, w.Body)
	}
	return w.Body.String(), nil
}

// ask has a sandbox say who it is: its files, its environment, and whose
// credential the proxy sends for it.
func (l *realLife) ask(ctx context.Context, e *seqEntry) (secret string, err error) {
	sbx, err := l.n.acquire(ctx, e.ID)
	if err != nil {
		return "", err
	}
	sbx.proxy.UpstreamTLS = &tls.Config{RootCAs: l.upCAs}
	sh := `ls /data; echo "=$SECRET"; curl -sS --noproxy '' --max-time 20 ` + l.up + ` 2>&1`
	b, _ := json.Marshal(proto.ExecRequest{Cmd: []string{"sh", "-c", sh}, Cwd: "/"})
	out, err := l.guest(ctx, "POST", e.ID, "/v1/exec", string(b))
	if err != nil {
		return "", err
	}
	var res proto.ExecResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		return "", err
	}
	files, rest, _ := strings.Cut(res.Stdout, "=")
	secret, cred, _ := strings.Cut(rest, "\n")
	e.Files = strings.Fields(files)
	e.Policy = strings.TrimPrefix(backwards(cred), "cred-")
	return secret, nil
}

// do runs one operation and compares its result with the model. clean: nothing
// was arranged to go wrong.
func (l *realLife) do(ctx context.Context, e seqEntry, clean bool) {
	l.mu.Lock()
	l.last++
	e.N = l.last
	before, taken := l.model[e.ID], l.model[e.Other] != nil
	for _, id := range []string{e.ID, e.Other} {
		if s, ok := l.n.get(id); ok && s.state.get() == proto.StateError {
			clean = false // still in the way, until a reap gets rid of it
		}
	}
	if before != nil {
		before = before.clone()
	}
	from, byUser := "nothing", false
	if s, ok := l.n.get(e.ID); ok {
		from, byUser = s.state.get(), s.pauseReason() == proto.PausedByUser
	}
	l.write(e)
	l.mu.Unlock()

	began := time.Now()
	var err error
	var secret string
	switch e.Op {
	case "create":
		_, err = l.n.Create(ctx, proto.NodeCreateRequest{ID: e.ID, Template: "base", Env: map[string]string{"SECRET": e.Tag}, Egress: l.policy(e.Tag)})
	case "write":
		_, err = l.guest(ctx, "PUT", e.ID, "/v1/files?path=/data/"+e.Tag, "x")
	case "read":
		secret, err = l.ask(ctx, &e)
	case "pause":
		_, err = l.n.Pause(ctx, e.ID)
	case "resume":
		_, err = l.n.Resume(ctx, e.ID)
	case "reap":
		var s *entry
		if s, err = l.n.lock(e.ID); err == nil {
			l.n.reapOne(ctx, s)
			s.op.Unlock()
		}
	case "fork":
		_, err = l.n.Fork(ctx, e.ID, e.Other)
	case "egress":
		err = l.n.SetEgress(e.ID, *l.policy(e.Tag))
	case "destroy":
		err = l.n.Destroy(ctx, e.ID)
	}
	took := time.Since(began)

	l.mu.Lock()
	defer l.mu.Unlock()
	e.End = true
	if err != nil {
		e.Err = err.Error()
	}
	if s, ok := l.n.get(e.ID); ok {
		e.State = s.state.get()
	}
	l.write(e)
	l.t.Logf("%d %s %s %s %s: %s, %v (%v)", e.N, e.Op, e.ID, e.Other, e.Tag, e.State, err, took.Round(time.Millisecond))
	if err == nil {
		l.t.Logf("%s%s,%s,%s,%d", tookPrefix, e.Op, from, e.State, took.Microseconds())
	}

	exists := before != nil
	if byUser && (e.Op == "write" || e.Op == "read") {
		if err == nil || !strings.Contains(err.Error(), errPausedByUser.Error()) && !strings.Contains(err.Error(), proto.CodeSandboxPaused) {
			l.t.Errorf("%s of %s, which a client had paused: %v", e.Op, e.ID, err)
		}
		return
	}
	switch {
	case err == nil && (e.Op == "create" && exists || e.Op == "fork" && taken):
		l.t.Errorf("%s: the id was taken", e.Op)
	case err == nil && e.Op != "create" && !exists:
		l.t.Errorf("%s of a sandbox that is not there", e.Op)
	case err != nil && clean && exists == (e.Op != "create") && !(e.Op == "fork" && taken):
		l.t.Errorf("%s %s failed although nothing went wrong: %v", e.Op, e.ID, err)
	}
	if err == nil && e.Op == "read" && exists {
		l.compare(e, secret, before)
	}
}

func (l *realLife) compare(e seqEntry, secret string, want *realSandbox) {
	if secret != want.secret {
		l.t.Errorf("%s has the environment of %q, want %q", e.ID, secret, want.secret)
	}
	if !want.policies[e.Policy] {
		l.t.Errorf("the proxy of %s sent the credential of %q, want one of %v", e.ID, e.Policy, want.policies)
	}
	for f := range want.acked {
		if !slices.Contains(e.Files, f) {
			l.t.Errorf("%s lost %s", e.ID, f)
		}
	}
	for _, f := range e.Files {
		if !want.acked[f] && !want.maybe[f] {
			l.t.Errorf("%s has %s, which was never written in it", e.ID, f)
		}
	}
}

// boots lists the containers that runsc runs under dir, from the process table.
func boots(dir string) []string {
	ids := map[string]bool{}
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range procs {
		b, _ := os.ReadFile(p)
		args := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
		if slices.Contains(args, "boot") && strings.Contains(string(b), dir) {
			ids[args[len(args)-1]] = true
		}
	}
	return slices.Sorted(maps.Keys(ids))
}

func dirNames(dir string) []string {
	es, _ := os.ReadDir(dir)
	var out []string
	for _, e := range es {
		if e.Name() != ".lock" {
			out = append(out, e.Name())
		}
	}
	return out
}

// check is what holds while no operation runs.
func (l *realLife) check() {
	l.t.Helper()
	var want, live []string
	for id := range l.model {
		want = append(want, id)
	}
	unsure := map[string]bool{} // what is stuck may or may not be in the runtime
	for id, e := range l.n.sbx {
		switch state := e.state.get(); {
		case state == proto.StateError:
			unsure[id] = true
			if l.model[id] == nil {
				want = append(want, id) // it goes with the next reap
			}
		case state == proto.StatePaused && e.manifest != nil:
			unsure[id] = true
		case state == proto.StateRunning || state == proto.StatePaused:
			live = append(live, id)
		}
	}
	slices.Sort(want)
	slices.Sort(live)
	held := slices.Sorted(slices.Values(*l.n.held()))
	if !slices.Equal(held, want) {
		l.t.Errorf("the node holds %v, want %v", held, want)
	}
	skip := func(id string) bool { return unsure[id] }
	if got := slices.DeleteFunc(boots(l.dir), skip); !slices.Equal(got, live) {
		l.t.Errorf("runsc runs %v, want %v", got, live)
	}
	if got := slices.DeleteFunc(dirNames(filepath.Join(l.dir, "containers")), skip); !slices.Equal(got, live) {
		l.t.Errorf("directories of %v, want %v", got, live)
	}
	for _, id := range dirNames(filepath.Join(l.dir, "snapshots", "sandboxes")) {
		if l.n.sbx[id] == nil {
			l.t.Errorf("the store still has %s", id)
		}
	}
	for _, f := range dirNames(filepath.Join(l.dir, "hibernated")) {
		if id, _, _ := strings.Cut(f, "."); l.n.sbx[id] == nil {
			l.t.Errorf("the record %s was left", f)
		}
	}
}

// round runs one operation on each of a few sandboxes, all at once.
func (l *realLife) round(rnd *rand.Rand, life int, faults bool) {
	ids := slices.Clone(seqIDs)
	rnd.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
	var wg sync.WaitGroup
	for len(ids) > 0 {
		e := seqEntry{ID: ids[0]}
		ids = ids[1:]
		e.Tag = fmt.Sprintf("t%d-%d-%d", life, rnd.IntN(1<<30), len(ids))
		op := rnd.IntN(14)
		l.mu.Lock()
		if l.model[e.ID] == nil && op < 11 {
			op = 11
		}
		l.mu.Unlock()
		switch op {
		case 0, 1:
			e.Op = "write"
		case 2, 3:
			e.Op = "read"
		case 4:
			e.Op = "pause"
		case 5:
			e.Op = "resume"
		case 6, 7, 8:
			e.Op = "reap"
		case 9:
			e.Op = "egress"
		case 10:
			e.Op = "destroy"
		case 11:
			e.Op = "create"
		default:
			if len(ids) == 0 {
				continue
			}
			e.Op = "fork"
			e.Other, ids = ids[0], ids[1:]
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		clean := true
		if faults && rnd.IntN(3) == 0 {
			clean = false
			k, after, at := faultKind(1+rnd.IntN(3)), time.Duration(rnd.IntN(400))*time.Millisecond, e.ID
			if e.Op == "fork" && rnd.IntN(2) == 0 {
				at = e.Other
			}
			if k == callerGone {
				defer time.AfterFunc(after, cancel).Stop()
			} else {
				l.rt.mu.Lock()
				l.rt.plan[at] = k
				l.rt.mu.Unlock()
			}
		}
		goIn(&wg, func() { l.do(ctx, e, clean) })
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Minute):
		panic("an operation hangs") // with all goroutines
	}
	l.rt.mu.Lock()
	clear(l.rt.plan)
	l.rt.mu.Unlock()
}

// restate writes the model in a new journal, that needs none before it.
func (l *realLife) restate() {
	path := filepath.Join(l.dir, journalName)
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		l.t.Fatal(err)
	}
	l.journal = f
	was := l.model
	l.model = realModel{}
	for _, id := range slices.Sorted(maps.Keys(was)) {
		m := was[id]
		l.write(seqEntry{Op: "create", ID: id, Tag: m.secret})
		l.write(seqEntry{Op: "create", ID: id, Tag: m.secret, End: true})
		for p := range m.policies {
			l.write(seqEntry{Op: "read", ID: id, End: true, Files: slices.Sorted(maps.Keys(m.acked)), Policy: p, State: proto.StateRunning})
		}
	}
	if err := os.Rename(path+".new", path); err != nil {
		l.t.Fatal(err)
	}
}

// TestGVisorSequenceLife is one life of the node of TestRealGVisorSequences.
func TestGVisorSequenceLife(t *testing.T) {
	dir := os.Getenv(seqDirEnv)
	if dir == "" {
		t.Skip("helper process of TestRealGVisorSequences")
	}
	var seed uint64
	var life int
	var how string
	if _, err := fmt.Sscan(os.Getenv(seqLifeEnv), &seed, &life, &how); err != nil {
		t.Fatal(err)
	}
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, backwards(r.Header.Get("X-Key"))) // as it is, the proxy would mask it
	}))
	defer up.Close()

	l := &realLife{t: t, dir: dir, up: up.URL, upCAs: x509.NewCertPool(), model: realModel{}}
	l.upCAs.AddCert(up.Certificate())
	old, err := os.Open(filepath.Join(dir, journalName))
	if err == nil {
		for sc := bufio.NewScanner(old); sc.Scan(); {
			var e seqEntry
			if json.Unmarshal(sc.Bytes(), &e) == nil { // the last line may be cut
				l.model.add(e)
			}
		}
		old.Close()
	}

	l.n = gvisorNode(t, dir, os.Getenv("SAFEPIT_TEST_GVISOR_TEMPLATES"))
	inner := l.n.cfg.Runtime
	l.rt = &stepFaults{Runtime: inner, EgressBinder: inner.(runtime.EgressBinder), plan: map[string]faultKind{}}
	l.n.cfg.Runtime = l.rt

	held := *l.n.held()
	t.Logf("life %d holds %v", life, held)
	for id, m := range l.model {
		if !slices.Contains(held, id) {
			if m.hibernated {
				t.Errorf("%s was hibernated and is gone", id)
			}
			delete(l.model, id)
		}
	}
	for _, id := range held {
		if l.model[id] == nil {
			t.Fatalf("%s came back from the dead", id)
		}
	}
	l.check()
	l.journal, err = os.OpenFile(filepath.Join(dir, journalName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range held {
		l.do(context.Background(), seqEntry{Op: "read", ID: id}, true)
	}
	if t.Failed() {
		return
	}
	l.restate()
	os.Stdout.WriteString("\nready\n")

	if how == "last" {
		for _, id := range *l.n.held() {
			l.do(context.Background(), seqEntry{Op: "destroy", ID: id}, true)
		}
		l.check()
	} else {
		rnd := rand.New(rand.NewPCG(seed, uint64(life)))
		for i := 0; i < realRounds && !t.Failed(); i++ {
			l.round(rnd, life, how == "faults")
			l.check()
		}
	}
	if err := l.n.Close(); err != nil {
		t.Error(err)
	}
	if left := boots(dir); len(left) > 0 {
		t.Errorf("the node stopped and left %v", left)
	}
	if left := dirNames(filepath.Join(dir, "containers")); len(left) > 0 {
		t.Errorf("the node stopped and left the directories %v", left)
	}
}

// tookPrefix marks how long an operation took, with the state before and after.
const tookPrefix = "took: "

// opTimes are the microseconds of each kind of operation. They are of a loaded
// node: a round runs several at once.
type opTimes map[string][]int

func (o opTimes) add(text string) {
	for _, line := range strings.Split(text, "\n") {
		_, took, ok := strings.Cut(line, tookPrefix)
		f := strings.Split(strings.TrimSpace(took), ",")
		if !ok || len(f) != 4 {
			continue
		}
		if us, err := strconv.Atoi(f[3]); err == nil {
			op := fmt.Sprintf("%s, %s to %s", f[0], f[1], f[2])
			o[op] = append(o[op], us)
		}
	}
}

func (o opTimes) log(t *testing.T) {
	for _, op := range slices.Sorted(maps.Keys(o)) {
		us := o[op]
		slices.Sort(us)
		ms := func(i int) float64 { return float64(us[i]) / 1000 }
		t.Logf("%-40s %5d times, median %.1f ms, 95%% %.1f ms, max %.1f ms", op, len(us), ms(len(us)/2), ms(len(us)*95/100), ms(len(us)-1))
	}
}

func TestRealGVisorSequences(t *testing.T) {
	if os.Getenv("SAFEPIT_TEST_GVISOR_TEMPLATES") == "" {
		t.Skip("SAFEPIT_TEST_GVISOR_TEMPLATES is not set")
	}
	times := opTimes{}
	defer times.log(t)
	switch {
	case *seqSeed != 0:
		realSequence(t, times, *seqSeed)
	case *seqTime == 0:
		realSequence(t, times, 1)
	default:
		n := 0
		for end := time.Now().Add(*seqTime); time.Now().Before(end) && !t.Failed(); n++ {
			realSequence(t, times, rand.Uint64()|1)
		}
		t.Logf("%d sequences", n)
	}
}

func realSequence(t *testing.T, times opTimes, seed uint64) {
	dir := shortTempDir(t)
	defer os.RemoveAll(dir) // not at the end of all of them
	rnd := rand.New(rand.NewPCG(seed, 0))
	const lives = 4
	for life := 1; life <= lives; life++ {
		how := []string{"calm", "faults"}[rnd.IntN(2)]
		var kill <-chan time.Time
		after := time.Duration(rnd.IntN(1500)) * time.Millisecond
		if rnd.IntN(3) == 0 {
			after = 0 // it stops by itself
		}
		if life == lives {
			how, after = "last", 0
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestGVisorSequenceLife$", "-test.v", "-test.timeout=10m")
		cmd.Env = append(os.Environ(), seqDirEnv+"="+dir, fmt.Sprintf("%s=%d %d %s", seqLifeEnv, seed, life, how))
		out := &lifeOutput{ready: make(chan struct{})}
		cmd.Stdout, cmd.Stderr = out, out
		cmd.WaitDelay = 5 * time.Second // runsc has the same output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		ended := make(chan error, 1)
		go func() { ended <- cmd.Wait() }()
		ready, killed := out.ready, false
		var err error
		for running := true; running; {
			select {
			case <-ready:
				ready = nil
				if after > 0 {
					kill = time.After(after)
				}
			case <-kill:
				killed = true
				cmd.Process.Kill()
				kill = nil
			case err = <-ended:
				running = false
			}
		}
		text := out.String()
		times.add(text)
		if err != nil && !killed || strings.Contains(text, "_test.go") && strings.Contains(text, "--- FAIL") {
			t.Fatalf("seed %d, life %d (%s): %v\n%s", seed, life, how, err, text)
		}
		t.Logf("seed %d, life %d: %s, killed %v after %v", seed, life, how, killed, after)
	}
}

// lifeOutput keeps what a process says, and closes ready when it says that.
type lifeOutput struct {
	mu    sync.Mutex
	b     bytes.Buffer
	ready chan struct{}
	seen  bool
}

func (o *lifeOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.b.Write(p)
	if !o.seen && bytes.Contains(o.b.Bytes(), []byte("\nready\n")) {
		o.seen = true
		close(o.ready)
	}
	return len(p), nil
}

func (o *lifeOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

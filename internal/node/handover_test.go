package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

func (r *keptRuntime) LockFile() (*os.File, error) { return nil, nil }
func (r *keptRuntime) Movable(id string) error {
	if r.movable != nil {
		return r.movable(id)
	}
	_, err := r.Keep(id)
	return err
}
func (r *keptRuntime) Output(string) (*os.File, error) { return nil, nil }
func (r *keptRuntime) Settle()                         { r.settled.Add(1) }
func (r *keptRuntime) Unsettle()                       { r.settled.Add(-1) }
func (r *keptRuntime) Own() error                      { r.owns.Store(true); return nil }
func (r *keptRuntime) Retire() {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.closed = true
}

var _ runtime.Successor = (*keptRuntime)(nil)

// linked is two processes of a node that handed over: next has the sandboxes.
type linked struct {
	old, next    keptNode
	toOld, toNew *handover.Peer
}

func pairOfLinks(t *testing.T) (a, b *handover.Link) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "spho-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "l.sock")
	ln, err := handover.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := handover.Dial(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); s.Close() })
	return handover.NewLink(c), handover.NewLink(s)
}

// takeOver starts the node that takes the place of old, up to the commit.
func takeOver(t *testing.T, old keptNode, change ...func(*keptRuntime)) keptNode {
	t.Helper()
	if err := old.Settle(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	st, files, err := old.Switch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	a, b := pairOfLinks(t)
	sent := make(chan error, 1)
	go func() { sent <- a.Send("switch", st, files) }()
	m, err := b.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	files.Close()
	var got HandoverState
	if err := m.Into(&got); err != nil {
		t.Fatal(err)
	}
	from, err := TakeoverFrom(got, m)
	if err != nil {
		t.Fatal(err)
	}
	rt := &keptRuntime{hookRuntime: &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}, m: old.rt.m}
	for _, c := range change {
		c(rt)
	}
	disk, err := snapshot.NewDisk(old.disk.snaps)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	n := New(Config{ID: "n1", Runtime: rt, Snapshots: disk, StateDir: old.disk.state, SnapshotsPrivate: true, EgressHostAccess: true,
		HibernateAfter: time.Nanosecond, From: from, Logger: slog.New(slog.NewTextHandler(&lockedWriter{w: &log}, nil))})
	t.Cleanup(func() {
		if !n.moved() {
			n.Close()
		}
	})
	return keptNode{n, rt, &log, old.disk}
}

// handOver is a whole handover, over real links.
func handOver(t *testing.T, old keptNode) linked {
	t.Helper()
	next := takeOver(t, old)
	if f := next.Failed(); len(f) != 0 {
		t.Fatalf("not taken: %v\n%s", f, next.log)
	}
	a, b := pairOfLinks(t)
	l := linked{old: old, next: next}
	dir := t.TempDir()
	if d, err := os.MkdirTemp("/tmp", "spho-"); err == nil {
		dir = d
		t.Cleanup(func() { os.RemoveAll(d) })
	}
	ln, err := handover.Listen(filepath.Join(dir, "door.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handover.Doors(map[string]http.Handler{"node": next.Handler()})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	l.toOld = handover.NewPeer(a, func(m *handover.Message) (any, error) { return nil, next.FromOlder(m) })
	l.toNew = handover.NewPeer(b, func(m *handover.Message) (any, error) { return nil, old.FromNext(m) })
	old.Moved(handover.NewForward(filepath.Join(dir, "door.sock")).Door("node"), l.toNew.Tell)
	next.SetOlder(func(kind string, v any) {
		if err := l.toOld.Ask(context.Background(), kind, v, nil, 5*time.Second); err != nil {
			t.Error(err)
		}
	})
	if err := next.Own(nil); err != nil {
		t.Fatal(err)
	}
	return l
}

func callNode(t *testing.T, h http.Handler, method, path string, body any) (int, string) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(b)))
	return w.Code, w.Body.String()
}

func TestSandboxesMoveToTheNextProcessWhileTheyWork(t *testing.T) {
	tellEvery = 5 * time.Millisecond
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "upstream") }))
	defer up.Close()
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	policy := proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool)}
	if _, err := first.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", Egress: &policy}); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, first.Node, "sb2")
	mustCreate(t, first.Node, "sb3")
	for _, id := range []string{"sb2", "sb3"} {
		if _, err := first.Pause(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	first.reapUntilHibernated(t, "sb3")
	e := first.entry(t, "sb1")
	sock := strings.TrimPrefix(e.egressAddr, "unix:")

	// What is under way: a command, and a connection to the network.
	srv := httptest.NewServer(first.Handler())
	defer srv.Close()
	go1 := filepath.Join(t.TempDir(), "go")
	exec := make(chan string, 1)
	go func() {
		b, _ := json.Marshal(proto.ExecRequest{Shell: "echo begun; until [ -e " + go1 + " ]; do sleep 0.02; done; echo done", Cwd: "/"})
		resp, err := http.Post(srv.URL+"/internal/v1/sandboxes/sb1/guest/v1/exec", "application/json", bytes.NewReader(b))
		if err != nil {
			exec <- err.Error()
			return
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		exec <- string(out)
	}()
	eventually(t, "the command does not run", func() bool { return e.open.Load() == 1 })
	tunnel, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	target := strings.TrimPrefix(up.URL, "http://")
	fmt.Fprintf(tunnel, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	b := make([]byte, 12)
	if _, err := io.ReadFull(tunnel, b); err != nil || string(b) != "HTTP/1.1 200" {
		t.Fatalf("tunnel: %q %v", b, err)
	}

	l := handOver(t, first)
	next := l.next
	for id, want := range map[string]string{"sb1": proto.StateRunning, "sb2": proto.StatePaused, "sb3": proto.StateHibernated} {
		if s, err := next.Get(id); err != nil || s.State != want {
			t.Errorf("%s: %+v %v, want %s", id, s, err, want)
		}
	}
	ne := next.entry(t, "sb1")
	if o := ne.open.Load(); o != 1 {
		t.Errorf("the next process counts %d requests under way", o)
	}
	if code, body := callNode(t, next.Handler(), "GET", "/internal/v1/sandboxes/sb1/history", nil); code != 200 || !strings.Contains(body, `"state":"running"`) {
		t.Errorf("history while it runs: %d %s", code, body)
	}
	// Requests that still come to the old process.
	if code, body := callNode(t, first.Handler(), "POST", "/internal/v1/sandboxes", proto.NodeCreateRequest{ID: "sb4"}); code != 200 {
		t.Fatalf("a create through the old process: %d %s", code, body)
	}
	if _, err := next.Get("sb4"); err != nil {
		t.Errorf("sb4 is not in the next process: %v", err)
	}
	if code, body := callNode(t, first.Handler(), "POST", "/internal/v1/sandboxes/sb3/guest/v1/exec", proto.ExecRequest{Shell: "echo woken", Cwd: "/"}); code != 200 || !strings.Contains(body, "woken") {
		t.Errorf("exec in a hibernated sandbox through the old process: %d %s", code, body)
	}
	if _, err := first.lock("sb1"); !errors.Is(err, errMoved) {
		t.Errorf("the old process may still lock a sandbox: %v", err)
	}
	// New connections of the sandbox reach the next one, on the same socket.
	resp, err := unixProxyClient(t, sock).Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if in, _ := ne.proxy.Bytes(); in == 0 {
		t.Error("the old process still accepts connections of the sandbox")
	}
	// A narrower policy also ends what the old process let through.
	if err := next.SetEgress("sb1", proto.EgressPolicy{AllowDomains: []string{"api.example.com"}}); err != nil {
		t.Fatal(err)
	}
	_ = tunnel.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, tunnel); err != nil {
		t.Errorf("the tunnel that the policy forbids is still open: %v", err)
	}
	// The command goes on, and its end is known in the next process.
	if err := os.WriteFile(go1, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := <-exec; !strings.Contains(out, "begun") || !strings.Contains(out, "done") {
		t.Errorf("the command that was under way: %q", out)
	}
	eventually(t, "something is still open", func() bool { return ne.open.Load() == 0 })
	eventually(t, "the end of the command is not in the history", func() bool {
		_, body := callNode(t, next.Handler(), "GET", "/internal/v1/sandboxes/sb1/history", nil)
		return strings.Contains(body, `"state":"exited"`) && !strings.Contains(body, `"state":"running"`)
	})
	if n := first.OpenEgress(); n != 0 {
		t.Errorf("%d connections of sandboxes are left in the old process", n)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	next.OlderGone()
	if got := m.alive(); len(got) != 4 {
		t.Errorf("running after the old process ended: %v", got)
	}
	if got := runIn(t, ne, "echo ok"); got != "ok\n" {
		t.Errorf("exec: %q", got)
	}

	// Once more, from the process that took over.
	l2 := handOver(t, next)
	if got := runIn(t, l2.next.entry(t, "sb1"), "echo ok"); got != "ok\n" {
		t.Errorf("exec after the second handover: %q", got)
	}
}

func (k keptNode) reapUntilHibernated(t *testing.T, id string) {
	t.Helper()
	e := k.entry(t, id)
	e.op.Lock()
	e.setPausedBy(proto.PausedByIdle) // so that a request wakes it
	k.reapOne(t.Context(), e)
	e.op.Unlock()
	if st := e.state.get(); st != proto.StateHibernated {
		t.Fatalf("%s is %s\n%s", id, st, k.log)
	}
}

// Until the old process says so, the next one leaves everything as it is.
func TestNextProcessChangesNothingBeforeItOwnsTheNode(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	mustCreate(t, first.Node, "sb1")
	mustCreate(t, first.Node, "sb2")
	if _, err := first.Pause(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
	first.reapUntilHibernated(t, "sb2")
	// What a node that starts clears away.
	junk := []string{
		filepath.Join(d.state, "history", "gone.rec"), filepath.Join(d.state, "runs", "gone.json"),
		filepath.Join(d.state, "work", "image-1", "x"), filepath.Join(d.state, "hibernated", "gone.stale"),
		filepath.Join(d.snaps, "sandboxes", "gone", "hibernate", "mem"), filepath.Join(d.snaps, "sandboxes", "other", "files"),
		filepath.Join(d.state, "running", "gone.rec"),
	}
	for _, p := range junk {
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte("x"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	var before string
	files := func() string {
		var b strings.Builder
		for _, dir := range []string{d.state, d.snaps} {
			_ = filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
				if err == nil && !e.IsDir() {
					c, _ := os.ReadFile(p)
					fmt.Fprintf(&b, "%s %d %x\n", p, len(c), c[:min(len(c), 80)])
				}
				return nil
			})
		}
		return b.String()
	}
	next := takeOver(t, first, func(*keptRuntime) { before = files() })
	if f := next.Failed(); len(f) != 0 {
		t.Fatalf("not taken: %v", f)
	}
	if after := files(); after != before {
		t.Fatalf("files changed before the commit:\n%s\nbefore:\n%s", after, before)
	}
	if first.rt.settled.Load() != 1 || next.rt.owns.Load() {
		t.Error("the runtimes don't know who has the sandboxes")
	}
	first.Moved(http.NotFoundHandler(), func(string, any) error { return nil })
	if err := next.Own(nil); err != nil {
		t.Fatal(err)
	}
	next.OlderGone()
	for _, p := range junk {
		eventually(t, p+" is still there", func() bool { _, err := os.Stat(p); return os.IsNotExist(err) })
	}
	for _, id := range []string{"sb1", "sb2"} {
		if code, body := callNode(t, next.Handler(), "POST", "/internal/v1/sandboxes/"+id+"/guest/v1/exec", proto.ExecRequest{Shell: "echo ok", Cwd: "/"}); code != 200 {
			t.Errorf("%s: %d %s", id, code, body)
		}
	}
}

// A sandbox whose VM is going, as a client or by itself, is none that the
// handover would end.
func TestSandboxesThatEndDontBlockAHandover(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	n := startKept(t, d, m)
	for _, id := range []string{"sb1", "sb2", "sb3"} {
		mustCreate(t, n.Node, id)
	}
	var gone sync.Map
	n.rt.movable = func(id string) error {
		if _, ok := gone.Load(id); ok {
			return errors.New("the VMM of " + id + ": no such file or directory")
		}
		return nil
	}
	began, goOn := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(goOn) })
	t.Cleanup(release)
	n.rt.onDestroy = func(_ context.Context, id string) error {
		if id == "sb1" {
			gone.Store(id, true)
			close(began)
			<-goOn
		}
		return nil
	}
	destroyed := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		n.Handler().ServeHTTP(w, httptest.NewRequest("DELETE", "/internal/v1/sandboxes/sb1", nil))
		destroyed <- w.Code
	}()
	<-began
	gone.Store("sb2", true)
	time.AfterFunc(20*time.Millisecond, func() { n.rt.end("sb2", outOfMemory) }) // who waits for it hears a moment later
	if b := n.Blockers(); len(b) != 0 {
		t.Errorf("blockers: %v", b)
	}
	settled := make(chan error, 1)
	go func() { settled <- n.Settle(t.Context(), false) }()
	select {
	case err := <-settled:
		t.Fatalf("it did not wait for the delete: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	if err := <-settled; err != nil {
		t.Fatal(err)
	}
	if code := <-destroyed; code/100 != 2 {
		t.Errorf("the delete: %d", code)
	}
	st, files, err := n.Switch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	files.Close()
	if _, ok := st.Sandboxes["sb3"]; !ok || len(st.Sandboxes) != 1 {
		t.Errorf("handed over: %v", st.Sandboxes)
	}
	n.Unsettle()

	// One that runs and can't go still says no.
	gone.Store("sb3", true)
	if b := n.Blockers(); len(b) != 1 || b[0].Sandbox != "sb3" {
		t.Errorf("blockers: %v", b)
	}
	if err := n.Settle(t.Context(), false); err == nil || !strings.Contains(err.Error(), "sb3 can't be handed over") {
		t.Errorf("settled: %v", err)
	}
}

func TestFailedHandoverLeavesTheOldProcessAsItWas(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	mustCreate(t, first.Node, "sb1")
	mustCreate(t, first.Node, "sb2")
	h := first.Handler()

	next := takeOver(t, first, func(r *keptRuntime) { r.refuse = map[string]bool{"sb2": true} })
	if f := next.Failed(); len(f) != 1 || !strings.Contains(f["sb2"], "refused by the test") {
		t.Fatalf("not taken: %v", f)
	}
	if _, ok := first.EndedNow([]string{"sb2"}); ok {
		t.Error("a sandbox that runs passes for one that ended")
	}
	// Whatever comes meanwhile waits.
	answered := make(chan int, 2)
	for _, r := range []struct {
		path string
		body any
	}{{"/internal/v1/sandboxes", proto.NodeCreateRequest{ID: "sb3"}}, {"/internal/v1/sandboxes/sb1/guest/v1/exec", proto.ExecRequest{Shell: "true", Cwd: "/"}}} {
		go func() {
			b, _ := json.Marshal(r.body)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", r.path, bytes.NewReader(b)))
			answered <- w.Code
		}()
	}
	// So does what a sandbox opens: whose it is, is not decided yet.
	opened := make(chan error, 1)
	fromInside := unixProxyClient(t, strings.TrimPrefix(first.entry(t, "sb1").egressAddr, "unix:"))
	go func() {
		resp, err := fromInside.Get("http://198.51.100.1/") // which the policy refuses
		if err == nil {
			resp.Body.Close()
		}
		opened <- err
	}()
	select {
	case code := <-answered:
		t.Fatalf("a request was answered during the switch: %d", code)
	case err := <-opened:
		t.Fatalf("egress was answered during the switch: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	m.mu.Lock() // the process that failed is killed
	for _, vm := range m.vms {
		vm.owner = first.rt
	}
	m.mu.Unlock()
	first.Unsettle()
	if err := <-opened; err != nil {
		t.Errorf("egress that waited: %v", err)
	}
	for range 2 {
		if code := <-answered; code != http.StatusOK {
			t.Errorf("a request that waited got %d", code)
		}
	}
	if first.rt.settled.Load() != 0 {
		t.Error("the runtime is still settled")
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	if err := first.SetEgress("sb1", proto.EgressPolicy{AllowDomains: []string{"*"}, BlockPrivate: new(bool)}); err != nil {
		t.Fatal(err)
	}
	resp, err := unixProxyClient(t, strings.TrimPrefix(first.entry(t, "sb1").egressAddr, "unix:")).Get(up.URL)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("egress after the handover failed: %+v %v", resp, err)
	}
	if _, err := first.Pause(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
	first.reapUntilHibernated(t, "sb2")
	if !strings.Contains(string(must(os.ReadFile(first.eventsPath()))), "sandbox.") {
		t.Error("events are no longer written down")
	}
	if l := handOver(t, first); l.next.Count() != 3 { // and it may be tried again
		t.Errorf("%d sandboxes", l.next.Count())
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestSandboxThatEndsDuringTheSwitchHoldsNothingUp(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	mustCreate(t, first.Node, "sb1")
	mustCreate(t, first.Node, "sb2")
	next := takeOver(t, first, func(r *keptRuntime) {
		first.rt.end("sb2", "it ended by itself")
		r.refuse = map[string]bool{"sb2": true} // as when its process is gone
	})
	failed := next.Failed()
	ended, ok := first.EndedNow([]string{"sb2"})
	if len(failed) != 1 || !ok || ended["sb2"] != "it ended by itself" {
		t.Fatalf("failed %v, ended %v %v", failed, ended, ok)
	}
	first.Moved(http.NotFoundHandler(), func(string, any) error { return nil })
	if err := next.Own(ended); err != nil {
		t.Fatal(err)
	}
	if err := next.gone("sb2"); err == nil || !strings.Contains(err.Error(), "it ended by itself") {
		t.Errorf("sb2: %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.state, "running", "sb2.rec")); !os.IsNotExist(err) {
		t.Errorf("its record is left: %v", err)
	}
}

func TestSettlingHoldsOnlyWhatChangesSandboxes(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	memory := make(chan struct{})
	first := startKept(t, d, m)
	mustCreate(t, first.Node, "sb1")
	mustCreate(t, first.Node, "sb2")
	if _, err := first.Pause(t.Context(), "sb2"); err != nil {
		t.Fatal(err)
	}
	first.reapUntilHibernated(t, "sb2")
	first.rt.memory = memory // that of sb1 is still on its way
	h := first.Handler()

	settled := make(chan error, 1)
	go func() { settled <- first.Settle(t.Context(), false) }()
	eventually(t, "it does not settle", func() bool { return first.gate.is(gateSettling) })
	if code, body := callNode(t, h, "POST", "/internal/v1/sandboxes/sb1/guest/v1/exec", proto.ExecRequest{Shell: "echo ok", Cwd: "/"}); code != 200 {
		t.Fatalf("exec in a sandbox that runs: %d %s", code, body)
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, r := range []struct {
		path string
		body any
	}{{"/internal/v1/sandboxes", proto.NodeCreateRequest{ID: "sb3"}}, {"/internal/v1/sandboxes/sb2/guest/v1/exec", proto.ExecRequest{Shell: "true", Cwd: "/"}}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, _ := json.Marshal(r.body)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", r.path, bytes.NewReader(b)))
			codes[i] = w.Code
		}()
	}
	time.Sleep(30 * time.Millisecond)
	if _, err := first.Get("sb3"); err == nil {
		t.Error("a sandbox was made while the node settles")
	}
	if s, _ := first.Get("sb2"); s.State != proto.StateHibernated {
		t.Error("a sandbox was woken while the node settles")
	}
	close(memory)
	if err := <-settled; err != nil {
		t.Fatal(err)
	}
	first.Unsettle()
	wg.Wait()
	if !slices.Equal(codes, []int{200, 200}) {
		t.Errorf("what waited got %v", codes)
	}

	// Not for ever.
	first.rt.memory = make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if err := first.Settle(ctx, false); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "memory is still being loaded") {
		t.Errorf("settle that takes too long: %v", err)
	}
	close(first.rt.memory)
	if code, body := callNode(t, h, "POST", "/internal/v1/sandboxes", proto.NodeCreateRequest{ID: "sb4"}); code != 200 {
		t.Errorf("a create after it gave up: %d %s", code, body)
	}
}

// So does one that gives up.
func TestNextProcessThatGivesUpLeavesTheSandboxes(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	mustCreate(t, first.Node, "sb1")
	record := filepath.Join(d.state, "running", "sb1.rec")
	next := takeOver(t, first)
	before, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(record); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the record changed (%v)", err)
	}
	first.Unsettle()
	if _, err := first.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	// Its sandboxes end as if nobody had asked.
	if err := first.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
}

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// box is a machine whose sandboxes stay when the process that has them hands
// over: those of the local runtime, which here belong to the test.
type box struct {
	*runtime.Local
	mu     sync.Mutex
	paused map[string]bool
}

func newBox(t *testing.T) *box {
	t.Helper()
	l, err := runtime.NewLocal("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return &box{Local: l, paused: map[string]bool{}}
}

func (b *box) open(string, string, runtime.Options) (runtime.Runtime, error) { return &boxed{b}, nil }

// boxed is the runtime of one process on the box.
type boxed struct{ *box }

func (b *boxed) set(id string, paused bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.paused[id] = paused
}

func (b *boxed) Pause(ctx context.Context, id string) error {
	err := b.Local.Pause(ctx, id)
	if err == nil {
		b.set(id, true)
	}
	return err
}

func (b *boxed) Resume(ctx context.Context, id string) error {
	err := b.Local.Resume(ctx, id)
	if err == nil {
		b.set(id, false)
	}
	return err
}

func (b *boxed) Keep(id string) (*runtime.Kept, error) {
	if _, err := b.Exited(id); err {
		return nil, runtime.ErrNotFound
	}
	return &runtime.Kept{BootID: "box", ExecName: id}, nil
}

func (b *boxed) Adopt(ctx context.Context, spec runtime.Spec, k *runtime.Kept) (bool, error) {
	c, err := b.Dial(ctx, spec.ID, proto.VsockControlPort)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		c.Close()
	} else if !b.paused[spec.ID] {
		return false, err
	}
	return b.paused[spec.ID], nil
}

func (b *boxed) Spare(string, *runtime.Kept, ...string) bool { return false }
func (b *boxed) Release(string)                              {}
func (b *boxed) SweepLeftovers() error                       { return nil }
func (b *boxed) Retire()                                     {}
func (b *boxed) Close() error                                { return nil }

var (
	_ runtime.Keeper    = (*boxed)(nil)
	_ runtime.Successor = (*boxed)(nil)
)

// server is a server in a directory with a short name: its sockets are in there.
type server struct {
	t   *testing.T
	cfg Config
	log *syncBuffer
	key string
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func newServer(t *testing.T, change func(*Config)) (*server, *App) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sph-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s := &server{t: t, log: &syncBuffer{}}
	s.cfg = Config{Role: "all", Runtime: "local", Domain: "safepit-test.local", DataDir: dir, Listen: "127.0.0.1:0",
		Store: "sqlite:" + filepath.Join(dir, "safepit.db"), openRuntime: newBox(t).open,
		Logger: slog.New(slog.NewTextHandler(s.log, nil))}
	if change != nil {
		change(&s.cfg)
	}
	a, err := Start(t.Context(), s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("log:\n%s", s.log)
		}
	})
	s.key = a.APIKey
	return s, a
}

// next starts a process that takes the place of the one that runs.
func (s *server) next(opt TakeOptions) (*App, error) {
	s.t.Helper()
	from, err := Precede(s.t.Context(), s.cfg, opt)
	if err != nil {
		return nil, err
	}
	cfg := s.cfg
	cfg.From = from
	a, err := Start(s.t.Context(), cfg)
	if err == nil {
		s.t.Cleanup(func() { a.Close() })
	}
	return a, err
}

func (s *server) call(ctx context.Context, hc *http.Client, url, method string, in, out any) error {
	b, _ := json.Marshal(in)
	req, _ := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+s.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %s: %s", method, url, resp.Status, body)
	}
	if out != nil {
		return json.Unmarshal(body, out)
	}
	return nil
}

func (s *server) create(a *App) string {
	s.t.Helper()
	var sb proto.Sandbox
	hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	if err := s.call(s.t.Context(), hc, a.URL+"/v1/sandboxes", "POST", map[string]any{}, &sb); err != nil {
		s.t.Fatal(err)
	}
	return sb.ID
}

func (s *server) guest(a *App, id string, hc *http.Client) *guest.Client {
	return &guest.Client{Base: a.URL + "/v1/sandboxes/" + id, Public: true, HTTP: hc, Header: http.Header{"Authorization": {"Bearer " + s.key}}}
}

// Clients of a server that is replaced notice nothing: not those that call it,
// create sandboxes or change them, nor one whose command runs meanwhile.
func TestServerIsReplacedWhileItWorks(t *testing.T) {
	s, old := newServer(t, nil)
	id := s.create(old)

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var calls atomic.Int64
	var wg sync.WaitGroup
	clients := func(name string, do func(hc *http.Client) error) {
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tr := &http.Transport{}
				defer tr.CloseIdleConnections()
				for ctx.Err() == nil {
					if err := do(&http.Client{Transport: tr, Timeout: 20 * time.Second}); err != nil {
						t.Errorf("%s: %v", name, err)
						return
					}
					calls.Add(1)
				}
			}()
		}
	}
	clients("list", func(hc *http.Client) error {
		return s.call(t.Context(), hc, old.URL+"/v1/sandboxes", "GET", nil, nil)
	})
	clients("exec", func(hc *http.Client) error {
		r, err := s.guest(old, id, hc).Exec(t.Context(), proto.ExecRequest{Cmd: []string{"echo", "hi"}})
		if err == nil && r.Stdout != "hi\n" {
			err = fmt.Errorf("answered %+v", r)
		}
		return err
	})
	clients("create", func(hc *http.Client) error {
		var sb proto.Sandbox
		if err := s.call(t.Context(), hc, old.URL+"/v1/sandboxes", "POST", map[string]any{}, &sb); err != nil {
			return err
		}
		return s.call(t.Context(), hc, old.URL+"/v1/sandboxes/"+sb.ID, "DELETE", nil, nil)
	})

	type ended struct {
		out string
		err error
	}
	long := func(gate string) <-chan ended {
		done := make(chan ended, 1)
		go func() {
			tr := &http.Transport{}
			defer tr.CloseIdleConnections()
			r, err := s.guest(old, id, &http.Client{Transport: tr}).Exec(t.Context(),
				proto.ExecRequest{Cmd: []string{"sh", "-c", "echo start; while [ ! -e " + gate + " ]; do sleep 0.02; done; echo end"}})
			if err != nil {
				done <- ended{err: err}
				return
			}
			done <- ended{out: r.Stdout}
		}()
		return done
	}
	dir := t.TempDir()
	servers, commands := []*App{old}, []<-chan ended{}
	for i := range 3 {
		commands = append(commands, long(filepath.Join(dir, fmt.Sprint(i))))
		time.Sleep(200 * time.Millisecond)
		opt := TakeOptions{}
		if i == 2 {
			if _, err := s.next(opt); err == nil || !strings.Contains(err.Error(), "--end-old") {
				t.Fatalf("with two older processes: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "0"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if r := <-commands[0]; r.err != nil || r.out != "start\nend\n" {
				t.Fatalf("the command that ran over the handover: %q, %v", r.out, r.err)
			}
			// Its process has nothing left, but maybe idle connections.
			waitUntil(t, "nothing is open in the first process", func() bool {
				old := servers[2].olders()
				return len(old) < 2 || len(old[1].Open) == 0
			})
		}
		a, err := s.next(opt)
		if err != nil {
			t.Fatal(err)
		}
		if a.URL != old.URL {
			t.Fatalf("the new process is at %s, not %s", a.URL, old.URL)
		}
		last := servers[len(servers)-1]
		select {
		case <-last.HandedOver():
		case <-time.After(5 * time.Second):
			t.Fatal("the old process doesn't know that it handed over")
		}
		go last.Retire(context.WithoutCancel(t.Context()))
		servers = append(servers, a)
		before := calls.Load()
		waitUntil(t, "clients go on", func() bool { return calls.Load() > before+50 || t.Failed() })
	}
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range commands[1:] {
		if r := <-c; r.err != nil || r.out != "start\nend\n" {
			t.Errorf("command %d: %q, %v", i+1, r.out, r.err)
		}
	}
	waitUntil(t, "the old processes end", func() bool { return len(servers[3].olders()) == 0 })
	stop()
	wg.Wait()
	if n := calls.Load(); n < 100 {
		t.Errorf("only %d calls", n)
	}
	nodes, err := servers[3].Store.ListNodes(t.Context())
	if err != nil || len(nodes) != 1 {
		t.Errorf("nodes: %v, %v", nodes, err)
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not so after 20 s: %s", what)
		}
	}
}

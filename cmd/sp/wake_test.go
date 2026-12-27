package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// wakeGateway writes down the requests it gets and answers each as a gateway
// would, with nothing in the sandbox.
type wakeGateway struct {
	mu    sync.Mutex
	paths []string
	woken chan struct{}
	once  sync.Once
}

func newWakeGateway(t *testing.T) (*wakeGateway, string) {
	t.Helper()
	g := &wakeGateway{woken: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.paths = append(g.paths, r.Method+" "+r.URL.Path)
		g.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/wake"):
			w.WriteHeader(http.StatusAccepted)
			g.once.Do(func() { close(g.woken) })
		case strings.HasSuffix(r.URL.Path, "/files/list"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":"not found"}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	return g, srv.URL
}

func (g *wakeGateway) got() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.paths...)
}

func (g *wakeGateway) waitWoken(t *testing.T) {
	t.Helper()
	select {
	case <-g.woken:
	case <-time.After(5 * time.Second):
		t.Fatalf("no wake; requests: %v", g.got())
	}
}

// sp tunnel --listen wakes the sandbox when it starts, before the first
// connection: the user is still opening the program that connects.
func TestCLITunnelListenWakes(t *testing.T) {
	g, url := newWakeGateway(t)
	c, err := cliNewClient(url, "sp_test")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serveTunnels(ctx, c, ln, "sb1", 22) }()
	g.waitWoken(t)
	cancel()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if got := g.got(); len(got) != 1 || got[0] != "POST /v1/sandboxes/sb1/wake" {
		t.Errorf("requests: %v", got)
	}
}

// sp cp to a sandbox wakes it while it still reads what it copies.
func TestCLICopyWakesWhileItReads(t *testing.T) {
	g, url := newWakeGateway(t)
	c, err := cliNewClient(url, "sp_test")
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	old := cliIn
	cliIn = r
	t.Cleanup(func() { cliIn = old })
	go func() {
		<-g.woken // only then the end of stdin
		io.WriteString(w, "data")
		w.Close()
	}()
	done := make(chan error, 1)
	go func() {
		done <- cpToSandbox(context.Background(), url, c, cpSide{local: "-"}, cpSide{remote: true, id: "sb1", remotePath: "/a"}, false)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		w.CloseWithError(io.ErrClosedPipe)
		<-done // before cliIn is put back
		t.Fatalf("the copy waits for stdin, which waits for a wake; requests: %v", g.got())
	}
	if got := g.got(); len(got) == 0 || got[0] != "POST /v1/sandboxes/sb1/wake" {
		t.Errorf("requests: %v", got)
	}
}

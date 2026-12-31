package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// balancer is clients behind a load balancer: before each request it asks both
// gateways for /readyz, in turn over one connection that it keeps and over a new
// one, and takes the next that is ready. During a handover neither may say no.
func (s *server) balancer(urls ...string) (calls *atomic.Int64, stop func()) {
	calls = new(atomic.Int64)
	ctx, cancel := context.WithCancel(s.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		kept := &http.Client{Transport: &http.Transport{}, Timeout: 20 * time.Second}
		defer kept.CloseIdleConnections()
		for n := 0; ctx.Err() == nil; n++ {
			hc := kept
			if n%2 == 1 {
				hc = hcOnce()
			}
			for _, u := range urls {
				resp, err := hc.Get(u + "/readyz")
				if err != nil {
					s.t.Errorf("readyz: %v", err)
					return
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					s.t.Errorf("readyz: %s", resp.Status)
					return
				}
			}
			if err := s.call(context.WithoutCancel(ctx), hc, urls[n/2%len(urls)]+"/v1/sandboxes", "GET", nil, nil); err != nil {
				s.t.Errorf("through the balancer: %v", err)
				return
			}
			calls.Add(1)
		}
	}()
	stop = func() { cancel(); <-done }
	s.t.Cleanup(stop)
	return calls, stop
}

// Two gateways as on two hosts: their own data directories, one Postgres, and a
// relay over TLS. The node's tunnels are on the first, so that the clients of the
// second go through it. Each is replaced while the process before it still has a
// command open: both are replicas then, on a port of the range each.
func TestNetworkRelayGoesOnOverAHandover(t *testing.T) {
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "")
	dsn := emptyPostgres(t)
	gateway := func(join string) (*server, *App) {
		return newServer(t, func(c *Config) {
			c.Role, c.openRuntime, c.Store, c.HA, c.JoinToken, c.PreviewSecret = "gateway", nil, dsn, true, join, "preview"
			c.Migrate = "auto"
			first := freePorts(t, 3)
			c.RelayListen = fmt.Sprintf("127.0.0.1:%d-%d", first, first+2)
			if err := os.WriteFile(filepath.Join(c.DataDir, "cluster-secret"), []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
				t.Fatal(err)
			}
		})
	}
	one, a := gateway("")
	_, n := newServer(t, func(c *Config) {
		c.Role, c.Store, c.GatewayURL, c.JoinToken = "node", "", a.URL, a.JoinToken
	})
	two, b := gateway("")
	two.key = one.key

	id := one.create(a.URL)
	dir := t.TempDir()
	type ended struct {
		out string
		err error
	}
	long := func(url, gate string) <-chan ended {
		done := make(chan ended, 1)
		go func() {
			hc := hcOnce()
			r, err := two.guest(url, id, hc).Exec(t.Context(),
				proto.ExecRequest{Cmd: []string{"sh", "-c", "touch " + gate + ".began; while [ ! -e " + gate + " ]; do sleep 0.02; done; echo end"}})
			if err != nil {
				done <- ended{err: err}
				return
			}
			done <- ended{out: r.Stdout}
		}()
		waitUntil(t, "the command runs", func() bool { _, err := os.Stat(gate + ".began"); return err == nil })
		return done
	}
	replicas := func() map[string]bool {
		l, err := a.Store.(store.ReplicaStore).ListReplicas(t.Context(), time.Now().Add(-time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		at := map[string]bool{}
		for _, r := range l {
			at[r.InternalAddr] = true
		}
		return at
	}

	direct, relayed := long(a.URL, filepath.Join(dir, "direct")), long(b.URL, filepath.Join(dir, "relayed"))
	l := two.load(b.URL, id)
	balanced, stopBalancer := two.balancer(a.URL, b.URL)
	l.goesOn()
	a = one.replace(a)
	l.goesOn()
	if at := replicas(); len(at) != 3 {
		t.Errorf("after the first handover the replicas are at %v", at)
	}
	b = two.replace(b)
	l.goesOn()
	if at := replicas(); len(at) != 4 {
		t.Errorf("after the second handover the replicas are at %v", at)
	}
	for name, c := range map[string]<-chan ended{"direct": direct, "relayed": relayed} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if r := <-c; r.err != nil || r.out != "end\n" {
			t.Errorf("%s: %q, %v", name, r.out, r.err)
		}
	}
	waitUntil(t, "the old processes end", func() bool { return len(a.olders()) == 0 && len(b.olders()) == 0 })
	l.goesOn()
	l.stop()
	stopBalancer()
	if balanced.Load() < 20 {
		t.Errorf("only %d calls through the balancer", balanced.Load())
	}
	if at := replicas(); len(at) != 2 {
		t.Errorf("in the end the replicas are at %v", at)
	}
	if err := n.Shutdown(context.WithoutCancel(t.Context())); err != nil {
		t.Error(err)
	}
}

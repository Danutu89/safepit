package node

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// previewConns is a local runtime that knows the connections to the preview port
// of each sandbox.
type previewConns struct {
	*runtime.Local
	mu           sync.Mutex
	dialed, open map[string]int
}

type previewConn struct {
	net.Conn
	closed func()
}

func (c previewConn) Close() error { c.closed(); return c.Conn.Close() }

func (r *previewConns) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	c, err := r.Local.Dial(ctx, id, port)
	if err != nil || port != proto.VsockPreviewPort {
		return c, err
	}
	r.add(id, 1, 1)
	return previewConn{c, sync.OnceFunc(func() { r.add(id, 0, -1) })}, nil
}

func (r *previewConns) add(id string, dialed, open int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dialed[id] += dialed
	r.open[id] += open
}

func (r *previewConns) of(id string) (dialed, open int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dialed[id], r.open[id]
}

func (r *previewConns) want(t *testing.T, when, id string, dialed, open int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		d, o := r.of(id)
		if d == dialed && o == open {
			return
		}
		if d > dialed || time.Now().After(end) {
			t.Fatalf("%s: %d connections were opened to the previews of %s and %d still are, want %d and %d", when, d, id, o, dialed, open)
		}
	}
}

// The previews of a sandbox share connections: only with each other, and only
// while it runs.
func TestPreviewConnectionsAreKeptPerSandbox(t *testing.T) {
	var asked atomic.Int64
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s %s", r.Method, r.URL.Path, body)
	}))
	t.Cleanup(app.Close)
	port := app.Listener.Addr().(*net.TCPAddr).Port

	for _, tc := range []struct {
		name string
		do   func(n *Node, id string) error
		back bool // it can be used again
	}{
		{"pause", func(n *Node, id string) error { _, err := n.Pause(t.Context(), id); return err }, true},
		{"hibernate", func(n *Node, id string) error {
			_, err := n.Pause(t.Context(), id)
			hibernate(t, n, id)
			return err
		}, true},
		{"destroy", func(n *Node, id string) error { return n.Destroy(t.Context(), id) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, err := runtime.NewLocal("")
			if err != nil {
				t.Fatal(err)
			}
			rt := &previewConns{Local: local, dialed: map[string]int{}, open: map[string]int{}}
			store, err := snapshot.NewDisk(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			n := New(Config{Runtime: rt, Snapshots: store, HibernateAfter: time.Nanosecond, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			t.Cleanup(func() { n.Close() })
			h := n.Handler()
			ask := func(method, id, path, body string) {
				t.Helper()
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(method, fmt.Sprintf("/internal/v1/sandboxes/%s/preview/%d/%s", id, port, path), strings.NewReader(body)))
				if want := method + " /" + path + " " + body; w.Code != http.StatusOK || w.Body.String() != want {
					t.Fatalf("answer %d %q, want %q", w.Code, w.Body, want)
				}
			}
			mustCreate(t, n, "a")
			mustCreate(t, n, "b")
			for i := range 5 {
				ask("GET", "a", fmt.Sprint(i), "")
				ask("POST", "a", "form", strings.Repeat("x", i))
			}
			rt.want(t, "after ten requests", "a", 1, 1)
			ask("GET", "b", "other", "")
			rt.want(t, "after the requests to a", "b", 1, 1)

			if err := tc.do(n, "a"); err != nil {
				t.Fatal(err)
			}
			rt.want(t, "after the "+tc.name, "a", 1, 0)
			rt.want(t, "after the "+tc.name+" of a", "b", 1, 1)
			if tc.back {
				if _, err := n.Resume(t.Context(), "a"); err != nil {
					t.Fatal(err)
				}
				ask("GET", "a", "again", "")
				rt.want(t, "after it runs again", "a", 2, 1)
			}
		})
	}
}

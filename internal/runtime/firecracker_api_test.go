package runtime

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The VMM is the process a guest would take over first: the node must not
// read whatever it sends without an end.
func TestFirecrackerAnswerIsBounded(t *testing.T) {
	sock := filepath.Join(shortTempDir(t, "spfc-"), "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var sent atomic.Int64
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := []byte(strings.Repeat(" ", 64<<10))
		for sent.Load() < 64<<20 {
			n, err := w.Write(chunk)
			if err != nil {
				return
			}
			sent.Add(int64(n))
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newFCClient(sock)
	defer c.close()
	if err := c.put(ctx, "/actions", map[string]string{}); err != nil {
		t.Fatal(err)
	}
	var out struct{}
	if err := c.do(ctx, http.MethodGet, "/", nil, &out); err == nil {
		t.Fatal("an answer without an end was accepted")
	}
	if n := sent.Load(); n > 16<<20 {
		t.Fatalf("read %d MiB from the VMM", n>>20)
	}
}

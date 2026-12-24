package guest

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// streamServer answers an exec with body and, when hold is set, keeps the
// connection open afterwards.
func streamServer(t *testing.T, body string, hold bool) *Client {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, body)
		w.(http.Flusher).Flush()
		if hold {
			<-release
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return &Client{Base: srv.URL}
}

func TestExecStreamEndsAtExit(t *testing.T) {
	c := streamServer(t, "event: exit\ndata: {\"type\":\"exit\",\"exit_code\":3}\n\n", true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	code, err := c.ExecStream(ctx, proto.ExecRequest{Shell: "x"}, nil)
	if code != 3 || err != nil {
		t.Fatalf("exit = %d, err = %v, want 3 and no error", code, err)
	}
}

func TestExecStreamWithoutExitIsAnError(t *testing.T) {
	for _, body := range []string{
		"event: stdout\ndata: {\"type\":\"stdout\",\"data\":\"a\"}\n\n",
		"event: exit\ndata: {\"type\":\"exit\",\"exit_co",
	} {
		c := streamServer(t, body, false)
		code, err := c.ExecStream(context.Background(), proto.ExecRequest{Shell: "x"}, nil)
		if err == nil || err.Error() != "exec stream ended without an exit event" {
			t.Errorf("body %q: exit = %d, err = %v", body, code, err)
		}
	}
}

func TestReadSSELineIsBounded(t *testing.T) {
	r := &endless{}
	if err := ReadSSE(r, func(proto.ExecEvent) {}); err == nil {
		t.Fatal("an endless line was accepted")
	}
	if r.n > 64<<20 {
		t.Fatalf("read %d MiB", r.n>>20)
	}
}

type endless struct{ n int }

func (e *endless) Read(p []byte) (int, error) {
	if e.n > 256<<20 {
		return 0, io.EOF
	}
	for i := range p {
		p[i] = 'a'
	}
	e.n += len(p)
	return len(p), nil
}

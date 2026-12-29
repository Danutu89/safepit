package guest

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func waitProc(t *testing.T, c *Client, pid int) proto.Process {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		list, err := c.Procs(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range list {
			if p.PID == pid && !p.Running {
				return p
			}
		}
	}
	t.Fatal("the process did not end")
	return proto.Process{}
}

func TestStartWithALimit(t *testing.T) {
	_, c := newTestGuest(t)
	for _, x := range []struct {
		name, shell string
		limit       time.Duration
		code        int
		late        bool
	}{
		{"ends in time", "exit 3", time.Minute, 3, false},
		{"takes too long", "sleep 60 & wait", 50 * time.Millisecond, -1, true},
		{"no limit", "exit 4", 0, 4, false},
	} {
		t.Run(x.name, func(t *testing.T) {
			before := time.Now()
			res, err := c.Start(t.Context(), proto.ExecRequest{Shell: x.shell}, x.limit)
			if err != nil || res.PID == 0 {
				t.Fatalf("%+v, %v", res, err)
			}
			p := waitProc(t, c, res.PID)
			if p.ExitCode != x.code || p.TimedOut != x.late || p.OOMKilled {
				t.Errorf("%+v", p)
			}
			if p.EndedAt == nil || p.EndedAt.Before(before.Add(-time.Second)) || p.EndedAt.Before(p.StartedAt) {
				t.Errorf("started %v, ended %v", p.StartedAt, p.EndedAt)
			}
		})
	}
}

// The timeout_ms of a background process that a client starts means nothing, as
// before.
func TestClientTimeoutDoesNotEndABackgroundProcess(t *testing.T) {
	_, c := newTestGuest(t)
	res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "sleep 0.3; exit 5", TimeoutMs: 20, Background: true})
	if err != nil {
		t.Fatal(err)
	}
	if p := waitProc(t, c, res.PID); p.ExitCode != 5 || p.TimedOut {
		t.Errorf("%+v", p)
	}
}

func TestStartWithALimitOnAnOldGuest(t *testing.T) {
	_, c := newTestGuest(t)
	base, _ := url.Parse(c.Base)
	old := httputil.NewSingleHostReverseProxy(base)
	if c.HTTP != nil {
		old.Transport = c.HTTP.Transport
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(proto.HeaderStopAfter)
		old.ServeHTTP(w, r)
	}))
	defer srv.Close()
	_, err := (&Client{Base: srv.URL}).Start(t.Context(), proto.ExecRequest{Shell: "sleep 60"}, time.Minute)
	if !errors.Is(err, ErrNoTimeLimit) {
		t.Fatalf("err = %v", err)
	}
	list, err := c.Procs(t.Context())
	if err != nil || len(list) != 1 {
		t.Fatalf("%v, %v", list, err)
	}
	waitProc(t, c, list[0].PID)
}

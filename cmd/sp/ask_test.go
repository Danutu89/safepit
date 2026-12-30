package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// scaled makes the limits of asker n times shorter.
func scaled(t *testing.T, n time.Duration) {
	quiet, again, gone, poll := askQuiet, askAgain, askGone, jobsPoll
	t.Cleanup(func() { askQuiet, askAgain, askGone, jobsPoll = quiet, again, gone, poll })
	askQuiet, askAgain, askGone, jobsPoll = quiet/n, again/n, gone/n, 5*time.Millisecond
}

// jobServer is a gateway with a sandbox sb1 and its job 7, which wrote log. The
// job runs until ended.
type jobServer struct {
	log   []byte
	ended atomic.Bool
	// before, if set, runs before each answer; false means there is none.
	before func(w http.ResponseWriter, r *http.Request) bool

	mu    sync.Mutex
	asked map[string]int
}

func (s *jobServer) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked[path]
}

func (s *jobServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.asked == nil {
		s.asked = map[string]int{}
	}
	s.asked[r.URL.Path]++
	s.mu.Unlock()
	if s.before != nil && !s.before(w, r) {
		return
	}
	switch r.URL.Path {
	case "/healthz":
		fmt.Fprintln(w, "{}")
	case "/v1/sandboxes/sb1/procs":
		fmt.Fprintf(w, `[{"pid":7,"running":%v,"exit_code":3}]`, !s.ended.Load())
	case "/v1/sandboxes/sb1/procs/7/log":
		from, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		part := s.log[from:min(len(s.log), from+1<<20)]
		w.Header().Set(proto.HeaderLogOffset, strconv.Itoa(from))
		w.Header().Set(proto.HeaderLogEnd, strconv.Itoa(len(s.log)))
		w.Write(part)
	default:
		http.NotFound(w, r)
	}
}

// never holds a request until its client goes away.
func never(r *http.Request) bool { <-r.Context().Done(); return false }

func (s *jobServer) start(t *testing.T) { s.startWith(t, false) }

// startWith is start, with h2 as an HTTPS server that speaks HTTP/2.
func (s *jobServer) startWith(t *testing.T, h2 bool) {
	setupTestHome(t)
	srv := httptest.NewUnstartedServer(s)
	if h2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
		was := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = was })
		trusts := was.(*http.Transport).Clone()
		trusts.TLSClientConfig = &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
		http.DefaultTransport = trusts
	} else {
		srv.Start()
	}
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", testKey)
}

func isLog(r *http.Request) bool  { return strings.HasSuffix(r.URL.Path, "/log") }
func isProc(r *http.Request) bool { return strings.Contains(r.URL.Path, "/procs") }

// A server that takes connections and says nothing is given up, wherever in the
// command that starts.
func TestFollowersOfAServerThatIsGone(t *testing.T) {
	scaled(t, 200) // it asks after 150 ms and gives up after 600
	for name, args := range map[string][]string{"logs": {"logs", "-f", "sb1"}, "wait": {"wait", "sb1", "7"}, "wait for all": {"wait", "sb1"}} {
		for _, from := range []int32{1, 2, 3, 6} {
			t.Run(fmt.Sprint(name, " from ", from), func(t *testing.T) {
				var n atomic.Int32
				s := &jobServer{log: []byte("one\ntwo\n"), before: func(w http.ResponseWriter, r *http.Request) bool {
					return n.Add(1) < from || never(r)
				}}
				s.start(t)
				start := time.Now()
				code, out, _, err := jobsCLI(t, args...)
				took := time.Since(start)
				if code != 1 || err == nil || !strings.Contains(err.Error(), "cannot reach server at http://127.0.0.1:") || !strings.Contains(err.Error(), "nothing came from it for") {
					t.Fatalf("exit %d, %v", code, err)
				}
				if took < askGone || took > askGone+10*time.Second { // the machine may be busy
					t.Errorf("it took %s, want about %s", took, askGone)
				}
				if want := map[bool]string{true: "one\ntwo\n"}[args[0] == "logs" && from > 2]; out != want {
					t.Errorf("it printed %q, want %q", out, want)
				}
			})
		}
	}
}

// An answer that takes far longer than all limits, such as one that a sandbox
// has to wake for, is waited for while the server is there. The request isn't
// cut: the wake would start over.
func TestFollowersWaitForAWake(t *testing.T) {
	scaled(t, 300) // it asks after 100 ms and gives up after 400
	var cut atomic.Int32
	awake := make(chan struct{})
	time.AfterFunc(4*askGone, func() { close(awake) })
	s := &jobServer{log: []byte("one\n"), before: func(w http.ResponseWriter, r *http.Request) bool {
		if !isProc(r) {
			return true
		}
		select {
		case <-awake:
		case <-r.Context().Done():
			select {
			case <-awake: // the other one was answered
			default:
				cut.Add(1)
			}
			return false
		}
		return true
	}}
	s.ended.Store(true)
	s.start(t)
	code, out, _, err := jobsCLI(t, "logs", "-f", "sb1")
	if code != 0 || err != nil || out != "one\n" {
		t.Fatalf("exit %d, %q, %v", code, out, err)
	}
	if n := s.count("/v1/sandboxes/sb1/procs"); n > 3 { // twice, and once more after the log
		t.Errorf("the list was asked for %d times", n)
	}
	if s.count("/healthz") == 0 || cut.Load() != 0 {
		t.Errorf("%d questions whether the server is there, %d requests cut", s.count("/healthz"), cut.Load())
	}
}

// A connection that nothing comes back on, to a server that is there, as after a
// change of the network: the request goes out on another one, and what is printed
// is printed once.
func TestFollowersOfALostConnection(t *testing.T) {
	scaled(t, 300)
	for _, at := range []string{"/procs", "/log", "half a log", "/procs with HTTP/2", "/log with HTTP/2", "half a log with HTTP/2"} {
		t.Run(at, func(t *testing.T) {
			at, h2 := strings.CutSuffix(at, " with HTTP/2")
			var dead sync.Map // by the address of the client
			var n atomic.Int32
			s := &jobServer{log: bytes.Repeat([]byte("0123456789abcde\n"), 200_000)} // four parts
			s.before = func(w http.ResponseWriter, r *http.Request) bool {
				if (r.ProtoMajor == 2) != h2 {
					t.Errorf("%s speaks %s", r.URL, r.Proto)
				}
				if _, ok := dead.Load(r.RemoteAddr); ok {
					return never(r)
				}
				if at == "half a log" && isLog(r) && n.Add(1) == 2 {
					w.Header().Set(proto.HeaderLogOffset, r.URL.Query().Get("offset"))
					w.Header().Set(proto.HeaderLogEnd, strconv.Itoa(len(s.log)))
					w.Header().Set("Content-Length", strconv.Itoa(1<<20))
					w.Write(s.log[:1000])
					w.(http.Flusher).Flush()
					dead.Store(r.RemoteAddr, true)
					return never(r)
				}
				if strings.HasSuffix(r.URL.Path, at) && n.Add(1) == 2 {
					s.ended.Store(true)
					dead.Store(r.RemoteAddr, true)
					return never(r)
				}
				return true
			}
			s.ended.Store(at != "/procs")
			s.startWith(t, h2)
			code, out, _, err := jobsCLI(t, "logs", "-f", "sb1")
			if code != 0 || err != nil || out != string(s.log) {
				t.Fatalf("exit %d, %d bytes of %d, %v", code, len(out), len(s.log), err)
			}
		})
	}
}

// A log that comes slowly, but comes, is not cut, not even when nothing else
// gets through beside it.
func TestFollowersOfASlowLog(t *testing.T) {
	scaled(t, 300)
	s := &jobServer{log: bytes.Repeat([]byte("0123456789abcde\n"), 2000)}
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/healthz" {
			return never(r)
		}
		if !isLog(r) {
			return true
		}
		w.Header().Set(proto.HeaderLogOffset, "0")
		w.Header().Set(proto.HeaderLogEnd, strconv.Itoa(len(s.log)))
		for i := range 40 { // for 5 times askGone
			w.Write(s.log[i*800 : (i+1)*800])
			w.(http.Flusher).Flush()
			time.Sleep(askGone / 8)
		}
		return false
	}
	s.ended.Store(true)
	s.start(t)
	code, out, _, err := jobsCLI(t, "logs", "-f", "sb1")
	if code != 0 || err != nil || out != string(s.log) {
		t.Fatalf("exit %d, %d bytes of %d, %v", code, len(out), len(s.log), err)
	}
	if n := s.count("/v1/sandboxes/sb1/procs/7/log"); n != 1 {
		t.Errorf("the log was asked for %d times", n)
	}
}

// Commands that wait for something else bear with ten answers that fail, or
// don't come.
func TestSoonEnds(t *testing.T) {
	scaled(t, 1000)
	_, err := soon(t.Context(), func(ctx context.Context) (int, error) { <-ctx.Done(); return 0, ctx.Err() })
	if err := cliError("http://x", err); err == nil || !strings.Contains(err.Error(), "cannot reach server at http://x: nothing came from it for 30ms") {
		t.Error(err)
	}
}

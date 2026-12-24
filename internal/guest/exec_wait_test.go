//go:build linux || darwin

package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func postExec(t *testing.T, url string, req proto.ExecRequest) (*http.Response, error) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/exec", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(hr)
}

// A command whose caller waits for the whole answer is stopped too when the
// connection died, whether it writes or not: its output stays in the guest.
func TestExecDeadConnection(t *testing.T) {
	for name, loop := range map[string]string{"quiet": `exec sleep 100`, "writes": `while :; do echo tick; sleep 0.02; done`} {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestGuest(t)
			s.pingEvery = 20 * time.Millisecond
			url, cut := breakableGuest(t, s)
			pidFile := filepath.Join(t.TempDir(), "pid")
			go func() {
				resp, err := postExec(t, url, proto.ExecRequest{Shell: `echo $$ > ` + pidFile + `.tmp; mv ` + pidFile + `.tmp ` + pidFile + `; ` + loop})
				if err == nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}()
			waitFor(t, "the command starts", exists(pidFile))
			cut()
			waitFor(t, "the request ends", func() bool { return s.inFlight.Load() == 0 })
			b, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Errorf("the command still runs (%v)", err)
			}
		})
	}
}

// The answer of a long command is the same object, after blank lines that JSON
// allows and that don't count as activity.
func TestExecLongAnswer(t *testing.T) {
	s, _ := newTestGuest(t)
	s.pingEvery = 10 * time.Millisecond
	srv := httptest.NewServer(s.ControlHandler())
	defer srv.Close()
	goOn := filepath.Join(t.TempDir(), "go")
	resp, err := postExec(t, srv.URL, proto.ExecRequest{Shell: `until [ -e ` + goOn + ` ]; do sleep 0.02; done; echo out; echo err >&2; exit 7`})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || ct != "application/json" {
		t.Errorf("answer %d, %q", resp.StatusCode, ct)
	}
	last := s.lastActivity.Load()
	blank := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, blank); err != nil || string(blank) != "\n\n\n\n\n" {
		t.Fatalf("a quiet command sent %q, %v", blank, err)
	}
	if got := s.lastActivity.Load(); got != last {
		t.Error("a ping counted as activity")
	}
	if err := os.WriteFile(goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var res proto.ExecResult
	if err := json.Unmarshal(rest, &res); err != nil {
		t.Fatalf("%q: %v", rest, err)
	}
	if res.Stdout != "out\n" || res.Stderr != "err\n" || res.ExitCode != 7 || res.DurationMs <= 0 {
		t.Errorf("result = %+v", res)
	}
}

// A command that ends before the first ping, or can't be run, answers as ever.
func TestExecShortAnswerIsUnchanged(t *testing.T) {
	s, _ := newTestGuest(t)
	srv := httptest.NewServer(s.ControlHandler())
	defer srv.Close()
	resp, err := postExec(t, srv.URL, proto.ExecRequest{Shell: "echo hi"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.ContentLength != int64(len(b)) || !bytes.HasPrefix(b, []byte("{")) {
		t.Errorf("Content-Length %d, body %q", resp.ContentLength, b)
	}
	resp, err = postExec(t, srv.URL, proto.ExecRequest{})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("no command: %d", resp.StatusCode)
	}
}

// heldWriter holds up what is flushed until release is closed.
type heldWriter struct {
	*httptest.ResponseRecorder
	release chan struct{}
}

func (w heldWriter) Flush() { <-w.release }

// A client too slow for a ping changes neither how the command ended nor how
// long it took.
func TestExecResultWithASlowClient(t *testing.T) {
	s, _ := newTestGuest(t)
	s.pingEvery = 10 * time.Millisecond
	w := heldWriter{httptest.NewRecorder(), make(chan struct{})}
	time.AfterFunc(1500*time.Millisecond, func() { close(w.release) })
	s.handleExec(w, httptest.NewRequest(http.MethodPost, "/v1/exec", strings.NewReader(`{"shell":"sleep 0.1; exit 7","timeout_ms":1000}`)))
	var res proto.ExecResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("%q: %v", w.Body, err)
	}
	if !strings.HasPrefix(w.Body.String(), "\n") {
		t.Error("no ping was held up")
	}
	if res.ExitCode != 7 || res.TimedOut || res.DurationMs >= 1000 {
		t.Errorf("result = %+v", res)
	}
}

// heldPings holds up a ping that comes after some output, until release is
// closed, as a client that doesn't read does.
type heldPings struct {
	*httptest.ResponseRecorder
	held    chan struct{} // closed when there is one
	once    sync.Once
	release chan struct{}
}

func (w *heldPings) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(": ping")) && bytes.Contains(w.Body.Bytes(), []byte("out")) {
		w.once.Do(func() { close(w.held) })
		<-w.release
	}
	return w.ResponseRecorder.Write(p)
}

func (w *heldPings) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

// ownDeadline is a context whose deadline passes when the test says so.
type ownDeadline struct {
	context.Context
	passed chan struct{}
	asked  chan struct{} // closed when somebody looks whether it passed
	once   sync.Once
}

func (c *ownDeadline) Done() <-chan struct{} { return c.passed }

func (c *ownDeadline) Err() error {
	defer c.once.Do(func() { close(c.asked) })
	select {
	case <-c.passed:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A command that ended before its timeout ended as it did, however long a slow
// client holds up what is still to be sent.
func TestExecStreamResultWithASlowClient(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			s, _ := newTestGuest(t)
			s.pingEvery = 10 * time.Millisecond
			dir := t.TempDir()
			pidFile, goOn := filepath.Join(dir, "pid"), filepath.Join(dir, "go")
			w := &heldPings{ResponseRecorder: httptest.NewRecorder(), held: make(chan struct{}), release: make(chan struct{})}
			ctx := &ownDeadline{Context: t.Context(), passed: make(chan struct{}), asked: make(chan struct{})}
			release := sync.OnceFunc(func() { close(w.release) })
			defer release()
			done := make(chan struct{})
			go func() {
				defer close(done)
				// The last byte starts a character that never ends: it is held back.
				s.execStream(ctx, w, proto.ExecRequest{Shell: `echo $$ > ` + pidFile + `; printf 'out\303'; until [ -e ` + goOn + ` ]; do sleep 0.02; done; exit ` + strconv.Itoa(code)})
			}()
			await := func(what string, c <-chan struct{}) {
				t.Helper()
				select {
				case <-c:
				case <-time.After(10 * time.Second):
					t.Fatalf("timed out waiting until %s", what)
				}
			}
			await("a ping is held up", w.held)
			b, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(goOn, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the command ends", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
			// How a failed command ended is looked up now, not once the client reads.
			select {
			case <-ctx.asked:
			case <-time.After(time.Second):
			}
			close(ctx.passed)
			release()
			await("the answer ends", done)

			var evs []proto.ExecEvent
			if err := ReadSSE(w.Body, func(ev proto.ExecEvent) { evs = append(evs, ev) }); err != nil {
				t.Fatal(err)
			}
			want := []proto.ExecEvent{{Type: "stdout", Data: "out"}, {Type: "stdout", Data: "\ufffd"}, {Type: "exit", ExitCode: code}}
			if !slices.Equal(evs, want) {
				t.Errorf("events = %+v, want %+v", evs, want)
			}
		})
	}
}

// A command that does run into its timeout says so, after its output.
func TestExecStreamTimeout(t *testing.T) {
	_, c := newTestGuest(t)
	var evs []proto.ExecEvent
	code, err := c.ExecStream(t.Context(), proto.ExecRequest{Shell: `echo out; exec sleep 100`, TimeoutMs: 1000}, func(ev proto.ExecEvent) { evs = append(evs, ev) })
	want := []proto.ExecEvent{{Type: "stdout", Data: "out\n"}, {Type: "error", Data: "timed out"}, {Type: "exit", ExitCode: -1}}
	if err != nil || code != -1 || !slices.Equal(evs, want) {
		t.Errorf("exit %d, %v, events = %+v, want %+v", code, err, evs, want)
	}
}

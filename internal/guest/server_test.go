package guest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func newTestGuest(t *testing.T) (*Server, *Client) {
	t.Helper()
	root := t.TempDir()
	s, err := New(Config{Root: root, StateDir: t.TempDir(), Env: map[string]string{"SAFEPIT_TEST": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.ControlHandler())
	t.Cleanup(func() { s.Close(); ts.Close() })
	return s, &Client{Base: ts.URL, HTTP: ts.Client()}
}

func TestExecForeground(t *testing.T) {
	_, c := newTestGuest(t)
	ctx := context.Background()
	res, err := c.Exec(ctx, proto.ExecRequest{Shell: "echo out; echo err >&2; echo $SAFEPIT_TEST; exit 3"})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || res.Stdout != "out\n1\n" || res.Stderr != "err\n" {
		t.Fatalf("unexpected result: %+v", res)
	}
	res, err = c.Exec(ctx, proto.ExecRequest{Cmd: []string{"pwd"}, Cwd: "sub"})
	if err == nil && res.ExitCode == 0 {
		t.Fatalf("cwd that does not exist should fail: %+v", res)
	}
}

// Output over the limit is cut; the caller has to be able to tell.
func TestExecSaysWhenOutputIsCut(t *testing.T) {
	_, c := newTestGuest(t)
	for _, tc := range []struct {
		shell          string
		stdout, stderr int
		truncated      bool
	}{
		{"head -c 8388608 /dev/zero | tr '\\0' x", maxOutput, 0, false},
		{"head -c 8388609 /dev/zero | tr '\\0' x", maxOutput, 0, true},
		{"echo ok; head -c 9000000 /dev/zero | tr '\\0' x >&2", 3, maxOutput, true},
	} {
		res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: tc.shell})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Stdout) != tc.stdout || len(res.Stderr) != tc.stderr || res.Truncated != tc.truncated || res.ExitCode != 0 {
			t.Errorf("%s: %d and %d bytes, truncated %v, exit code %d; want %+v", tc.shell, len(res.Stdout), len(res.Stderr), res.Truncated, res.ExitCode, tc)
		}
	}
}

// What went wrong stands at the end, however much came before it.
func TestExecKeepsTheEndOfALongOutput(t *testing.T) {
	_, c := newTestGuest(t)
	res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "echo first; head -c 20000000 /dev/zero | tr '\\0' x; echo; echo the error; exit 1"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || !strings.HasPrefix(res.Stdout, "first\nxxx") || !strings.HasSuffix(res.Stdout, "xxx\nthe error\n") ||
		!strings.Contains(res.Stdout, " bytes of output left out here]\n") || len(res.Stdout) > maxOutput || res.ExitCode != 1 {
		t.Errorf("%d bytes, truncated %v: %.40q ... %q", len(res.Stdout), res.Truncated, res.Stdout, res.Stdout[max(0, len(res.Stdout)-40):])
	}
}

func TestExecTimeoutKillsGroup(t *testing.T) {
	_, c := newTestGuest(t)
	start := time.Now()
	// The grandchild keeps stdout open; WaitDelay + group kill must still
	// return promptly.
	res, err := c.Exec(context.Background(), proto.ExecRequest{Shell: "sleep 30 & sleep 30", TimeoutMs: 200})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut {
		t.Fatalf("want timed out, got %+v", res)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("timeout took %s", d)
	}
}

func TestExecStream(t *testing.T) {
	_, c := newTestGuest(t)
	var out strings.Builder
	code, err := c.ExecStream(context.Background(), proto.ExecRequest{Shell: "echo a; echo b"}, func(ev proto.ExecEvent) {
		if ev.Type == "stdout" {
			out.WriteString(ev.Data)
		}
	})
	if err != nil || code != 0 || out.String() != "a\nb\n" {
		t.Fatalf("code=%d err=%v out=%q", code, err, out.String())
	}
}

func TestBackgroundAndStatus(t *testing.T) {
	_, c := newTestGuest(t)
	ctx := context.Background()
	res, err := c.Exec(ctx, proto.ExecRequest{Shell: "sleep 30", Background: true})
	if err != nil || res.PID == 0 {
		t.Fatalf("bg start: %+v %v", res, err)
	}
	st, _ := c.Status(ctx)
	if st.Background != 1 {
		t.Fatalf("want 1 background, got %+v", st)
	}
	if err := c.Kill(ctx, res.PID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st, _ = c.Status(ctx); st.Background == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("background process still running: %+v", st)
}

func TestFiles(t *testing.T) {
	s, c := newTestGuest(t)
	ctx := context.Background()
	if err := c.WriteFile(ctx, "/work/hello.txt", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	b, err := c.ReadFile(ctx, "/work/hello.txt")
	if err != nil || string(b) != "hi" {
		t.Fatalf("read: %q %v", b, err)
	}
	// ".." cannot escape the root.
	if err := c.WriteFile(ctx, "../../escape.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.cfg.Root + "/escape.txt"); err != nil {
		t.Fatalf("escape write should land inside root: %v", err)
	}
	list, err := c.ListFiles(ctx, "/work")
	if err != nil || len(list) != 1 || list[0].Path != "/work/hello.txt" {
		t.Fatalf("list: %+v %v", list, err)
	}
	_, err = c.ReadFile(ctx, "/nope")
	if se, ok := err.(*StatusError); !ok || se.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %v", err)
	}
}

// Files larger than one piece of copyFile, several at once: each keeps its own
// bytes, and a shorter one over a longer one leaves nothing of it.
func TestFilesOfManyPieces(t *testing.T) {
	_, c := newTestGuest(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			path := "/work/" + strconv.Itoa(i)
			for _, size := range []int{1<<20 + i, 256 << 10, 256<<10 + 1, 3} {
				want := bytes.Repeat([]byte{byte(i), byte(size), byte(size >> 8), 7, 11}, size/5+1)[:size]
				if err := c.WriteFile(t.Context(), path, want); err != nil {
					t.Errorf("write %d bytes: %v", size, err)
					return
				}
				got, err := c.ReadFile(t.Context(), path)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("read back %d bytes of %d: %v", len(got), size, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestSystemSyncNonInit(t *testing.T) {
	_, c := newTestGuest(t)
	ctx := context.Background()
	now := time.Now().UnixNano()

	// Non-init mode answers 200 with both flags false and changes nothing.
	res, err := c.Sync(ctx, proto.SyncRequest{UnixNano: now, Entropy: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	if res.ClockSet || res.Reseeded {
		t.Fatalf("non-init sync must change nothing: %+v", res)
	}

	statusErr := func(err error) int {
		t.Helper()
		var se *StatusError
		if !errors.As(err, &se) {
			t.Fatalf("want *StatusError, got %v", err)
		}
		return se.Code
	}
	if code := statusErr(func() error {
		_, err := c.Sync(ctx, proto.SyncRequest{UnixNano: 0, Entropy: []byte{1}})
		return err
	}()); code != http.StatusBadRequest {
		t.Fatalf("unix_nano <= 0: want 400, got %d", code)
	}
	if code := statusErr(func() error {
		_, err := c.Sync(ctx, proto.SyncRequest{UnixNano: now, Entropy: make([]byte, 513)})
		return err
	}()); code != http.StatusBadRequest {
		t.Fatalf("entropy > 512: want 400, got %d", code)
	}
	if _, err := c.Sync(ctx, proto.SyncRequest{UnixNano: now, Entropy: make([]byte, 512)}); err != nil {
		t.Fatalf("entropy == 512 should be accepted: %v", err)
	}

	// Malformed JSON is rejected too.
	req, _ := http.NewRequest(http.MethodPost, c.Base+"/v1/system/sync", strings.NewReader("{"))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad json: want 400, got %d", resp.StatusCode)
	}
}

func TestPreview(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("app:" + r.URL.Path))
	}))
	defer app.Close()
	port := app.Listener.Addr().(*net.TCPAddr).Port
	s, _ := newTestGuest(t)
	ps := httptest.NewServer(s.PreviewHandler())
	defer ps.Close()
	req, _ := http.NewRequest("GET", ps.URL+"/x", nil)
	req.Header.Set(proto.HeaderPreviewPort, strconv.Itoa(port))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := new(strings.Builder)
	_, _ = io.Copy(buf, resp.Body)
	if buf.String() != "app:/x" {
		t.Fatalf("got %q", buf.String())
	}
}

// A server in the sandbox may answer with a status net/http refuses to pass on.
func TestPreviewOfABadStatus(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		bufio.NewReader(c).ReadString('\n')
		io.WriteString(c, "HTTP/1.1 020 OK\r\nContent-Length: 0\r\n\r\n")
	}()
	s, err := New(Config{Root: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "http://guest/", nil)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	r.Header.Set(proto.HeaderPreviewPort, port)
	w := httptest.NewRecorder()
	s.PreviewHandler().ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", w.Code)
	}
}

// What a preview says when the app is there but doesn't answer, as when more
// connections come at once than it accepts.
func TestPreviewTellsNoAppFromNoAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.(*net.TCPConn).SetLinger(0) // a reset, as from a full queue
			c.Close()
		}
	}()
	s, _ := newTestGuest(t)
	ask := func() string {
		r := httptest.NewRequest("GET", "http://guest/", nil)
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		r.Header.Set(proto.HeaderPreviewPort, port)
		w := httptest.NewRecorder()
		s.PreviewHandler().ServeHTTP(w, r)
		if w.Code != http.StatusBadGateway {
			t.Errorf("status %d, want 502", w.Code)
		}
		return w.Body.String()
	}
	if got := ask(); !strings.Contains(got, "gave no answer") || strings.Contains(got, "nothing listening") {
		t.Errorf("an app that hangs up: %s", got)
	}
	ln.Close()
	if got := ask(); !strings.Contains(got, "nothing listening on port") {
		t.Errorf("no app: %s", got)
	}
}

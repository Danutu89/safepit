package guest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/transport"
)

const fuzzOutside = "not-for-the-sandbox"

// fuzzRoot builds a small tree with something outside it that must never be
// read or changed.
func fuzzRoot(t *testing.T) (s *Server, outside func()) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "root")
	for _, d := range []string{"root/work/sub", "root/etc", "root2"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{
		"secret": fuzzOutside, "root2/secret": fuzzOutside, "root/work/f": "inside", "root/etc/f": "etc", "root/.profile": "dot",
	} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.Symlink("../etc", filepath.Join(root, "work/etc"))
	os.Symlink("loop", filepath.Join(root, "work/loop"))
	os.Symlink("nowhere", filepath.Join(root, "work/dangling"))
	s, err := New(Config{Root: root, Workdir: filepath.Join(root, "work"), StateDir: filepath.Join(base, "state")})
	if err != nil {
		t.Fatal(err)
	}
	return s, func() {
		t.Helper()
		for _, n := range []string{"secret", "root2/secret"} {
			if b, err := os.ReadFile(filepath.Join(base, n)); err != nil || string(b) != fuzzOutside {
				t.Errorf("%s, outside the root, is now %q (%v)", n, b, err)
			}
		}
		for dir, want := range map[string][]string{".": {"root", "root2", "secret", "state"}, "root2": {"secret"}} {
			es, _ := os.ReadDir(filepath.Join(base, dir))
			var got []string
			for _, e := range es {
				got = append(got, e.Name())
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s, outside the root, now holds %q", dir, got)
			}
		}
	}
}

// oraclePath is where an API path leads, computed one element at a time.
func oraclePath(p string) string {
	var at []string
	if !strings.HasPrefix(p, "/") {
		at = []string{"work"}
	}
	for _, e := range strings.Split(p, "/") {
		switch e {
		case "", ".":
		case "..":
			if len(at) > 0 {
				at = at[:len(at)-1]
			}
		default:
			at = append(at, e)
		}
	}
	return "/" + strings.Join(at, "/")
}

// FuzzFiles: the file API works on the file the path names, inside the root,
// and blames the caller, not itself, for a path that can't be used.
func FuzzFiles(f *testing.F) {
	for _, p := range []string{
		"f", "/work/f", "../../secret", "/../secret", "/../root2/secret", "..", ".", "/", "//", "sub/../f",
		"etc/f", "etc/../f", "f/x", "loop", "loop/x", "dangling", "new/deep/file", "a\x00b", "\xff\xfe", "f/",
		strings.Repeat("n", 300), strings.Repeat("d/", 3000), "..\\secret", "%2e%2e/secret", "", "/.env", "/..x/y",
	} {
		for op := range byte(4) {
			f.Add(op, p, "", []byte("data"))
		}
	}
	f.Add(byte(1), "f", "755", []byte{})
	f.Add(byte(1), "f", "4755", []byte{})
	f.Add(byte(1), "f", "77777777777", []byte{})
	f.Add(byte(1), "f", "-1", []byte{})
	f.Add(byte(1), "f", "0", []byte{})
	f.Fuzz(func(t *testing.T, op byte, path, mode string, data []byte) {
		s, checkOutside := fuzzRoot(t)
		h := s.ControlHandler()
		do := func(method, route string, q url.Values, body []byte) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(method, "http://guest"+route+"?"+q.Encode(), bytes.NewReader(body))
			h.ServeHTTP(w, r)
			if strings.Contains(w.Body.String(), fuzzOutside) {
				t.Errorf("%s %s %q answers with what is outside the root", method, route, path)
			}
			if w.Code >= 500 {
				t.Errorf("%s %s %q: %d %s", method, route, path, w.Code, w.Body)
			}
			if w.Code >= 400 {
				var pe proto.Error
				if json.Unmarshal(w.Body.Bytes(), &pe) != nil || pe.Error == "" {
					t.Errorf("%s %s %q: %d without a reason: %q", method, route, path, w.Code, w.Body)
				}
				if root := s.cfg.Root; root != "/" && strings.Contains(pe.Error, filepath.Dir(root)) {
					t.Errorf("%s %s %q shows a host path: %s", method, route, path, pe.Error)
				}
			}
			return w
		}
		defer checkOutside()
		q := url.Values{"path": {path}}
		want := filepath.Join(s.cfg.Root, filepath.FromSlash(oraclePath(path)))
		before, beforeErr := os.ReadFile(want)
		switch op % 4 {
		case 0:
			if w := do("GET", "/v1/files", q, nil); (w.Code == 200) != (path != "" && beforeErr == nil) || w.Code == 200 && !bytes.Equal(w.Body.Bytes(), before) {
				t.Errorf("read %q: %d %q, the file says %q %v", path, w.Code, w.Body, before, beforeErr)
			}
		case 1:
			if mode != "" {
				q.Set("mode", mode)
			}
			w := do("PUT", "/v1/files", q, data)
			if left, _ := filepath.Glob(filepath.Join(s.cfg.Root, "*", ".safepit-write-*")); len(left) > 0 {
				t.Errorf("write %q left %q", path, left)
			}
			if w.Code != 200 {
				if after, err := os.ReadFile(want); !bytes.Equal(after, before) || (err == nil) != (beforeErr == nil) {
					t.Errorf("write %q failed with %d but the file is now %q", path, w.Code, after)
				}
				return
			}
			st, err := os.Lstat(want)
			if err != nil || !st.Mode().IsRegular() || st.Size() != int64(len(data)) {
				t.Errorf("write %q: %v %v", path, st, err)
				return
			}
			os.Chmod(want, 0o600)
			if after, _ := os.ReadFile(want); !bytes.Equal(after, data) {
				t.Errorf("write %q: wrote %q, the file has %q", path, data, after)
			}
			var res struct{ Path string }
			json.Unmarshal(w.Body.Bytes(), &res)
			if v, _ := strconv.ParseUint(mode, 8, 32); mode != "" && st.Mode() != os.FileMode(v) {
				t.Errorf("write %q with mode %q gave %v", path, mode, st.Mode())
			}
			if utf8.ValidString(path) && res.Path != oraclePath(path) {
				t.Errorf("write %q: the answer names %q, want %q", path, res.Path, oraclePath(path))
			}
		case 2:
			w := do("DELETE", "/v1/files", q, nil)
			if _, err := os.Lstat(want); w.Code == 204 && err == nil {
				t.Errorf("%q is still there after its deletion", path)
			}
			if _, err := os.Stat(s.cfg.Root); err != nil {
				t.Errorf("deleting %q took the root", path)
			}
		case 3:
			w := do("GET", "/v1/files/list", q, nil)
			if path == "" {
				want = filepath.Join(s.cfg.Root, "work")
			}
			es, err := os.ReadDir(want)
			if (w.Code == 200) != (err == nil) {
				t.Errorf("list %q: %d, want %v", path, w.Code, err)
			}
			if w.Code == 200 {
				var got []proto.FileEntry
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != len(es) {
					t.Errorf("list %q: %d entries of %d, %v", path, len(got), len(es), err)
				}
				for _, e := range got {
					if oraclePath(e.Path) != e.Path || !strings.HasSuffix(e.Path, "/"+e.Name) {
						t.Errorf("list %q: entry %q has the path %q", path, e.Name, e.Path)
					}
					if _, err := os.Lstat(filepath.Join(s.cfg.Root, e.Path)); err != nil && utf8.ValidString(e.Path) {
						t.Errorf("list %q: there is nothing at the path of entry %q: %v", path, e.Name, err)
					}
				}
			}
		}
	})
}

// FuzzStream: however the output of a command is cut into writes, the client
// gets all of it, as if it had come in one piece.
func FuzzStream(f *testing.F) {
	f.Add([]byte("caf\xc3\xa9 \xe2\x82\xac \xf0\x9f\x98\x80"), []byte{1})
	f.Add([]byte("\xff\xc3\xe2\x82\xf0\x9f\x98"), []byte{1, 2, 3})
	f.Add([]byte("a\r\n\r\ndata: x\n\nevent: exit\ndata: {\"type\":\"exit\"}\n\n\u2028<>&\x00"), []byte{3, 130})
	f.Add([]byte("\xed\xa0\x80\xed\xb0\x80\xc0\x80\xf4\x90\x80\x80"), []byte{2, 129, 1})
	f.Fuzz(func(t *testing.T, data, cuts []byte) {
		if len(cuts) == 0 {
			cuts = []byte{255}
		}
		var wire bytes.Buffer
		sse := &sseWriter{w: &wire}
		streams := [2]*sseStream{sse.stream("stdout"), sse.stream("stderr")}
		var sent [2][]byte
		for i, rest := 0, data; len(rest) > 0; i++ {
			cut := cuts[i%len(cuts)]
			n, which := min(int(cut&127), len(rest)), cut>>7
			if n == 0 {
				n = 1
			}
			if w, err := streams[which].Write(rest[:n]); w != n || err != nil {
				t.Fatalf("write = %d, %v", w, err)
			}
			sent[which] = append(sent[which], rest[:n]...)
			rest = rest[n:]
		}
		streams[0].flush()
		streams[1].flush()
		sse.send(proto.ExecEvent{Type: "exit", ExitCode: 7})

		got := map[string]string{}
		exits := 0
		err := ReadSSE(bytes.NewReader(wire.Bytes()), func(ev proto.ExecEvent) {
			got[ev.Type] += ev.Data
			if ev.Type == "exit" && ev.ExitCode == 7 {
				exits++
			}
		})
		if err != nil || exits != 1 {
			t.Fatalf("%v, %d exits", err, exits)
		}
		for i, kind := range []string{"stdout", "stderr"} {
			// Every byte that belongs to no character is replaced on its own.
			if want := string([]rune(string(sent[i]))); got[kind] != want {
				t.Errorf("%s = %q, want %q", kind, got[kind], want)
			}
		}
	})
}

// FuzzReadSSE: a stream cut anywhere gives the events before the cut, and
// nothing that wasn't sent.
func FuzzReadSSE(f *testing.F) {
	ok := "event: stdout\ndata: {\"type\":\"stdout\",\"data\":\"a\"}\n\nevent: exit\r\ndata: {\"type\":\"exit\",\"exit_code\":3}\r\n\r\n"
	f.Add([]byte(ok), uint16(70))
	f.Add([]byte("data: 1\n\ndata: {}\n\ndata:{\"type\":\"exit\"}\n"), uint16(9))
	f.Add([]byte("data: {\"type\":\"exit\",\"exit_code\":1e99}\n"), uint16(3))
	f.Fuzz(func(t *testing.T, raw []byte, cut uint16) {
		read := func(b []byte) (evs []proto.ExecEvent, err error) {
			err = ReadSSE(bytes.NewReader(b), func(ev proto.ExecEvent) { evs = append(evs, ev) })
			return
		}
		all, allErr := read(raw)
		var want []proto.ExecEvent
		var wantErr bool
		lines := strings.SplitAfter(string(raw), "\n")
		for _, l := range lines[:len(lines)-1] {
			var ev proto.ExecEvent
			if d, ok := strings.CutPrefix(l, "data: "); !ok {
				continue
			} else if json.Unmarshal([]byte(d), &ev) != nil {
				wantErr = true
				break
			}
			want = append(want, ev)
		}
		if !reflect.DeepEqual(all, want) || (allErr != nil) != wantErr {
			t.Fatalf("events %v (%v), want %v (error %v)", all, allErr, want, wantErr)
		}
		part, _ := read(raw[:min(int(cut), len(raw))])
		if len(part) > len(all) || !reflect.DeepEqual(part, all[:len(part)]) && len(part) > 0 {
			t.Fatalf("a cut stream gives %v, the whole one %v", part, all)
		}
	})
}

// FuzzAgentRequest: raw requests to the agent. Commands are left out: they
// would run here.
func FuzzAgentRequest(f *testing.F) {
	for _, s := range []string{
		"GET /healthz HTTP/1.1\r\nHost: guest\r\n\r\n",
		"GET /v1/status HTTP/1.1\r\nHost: guest\r\n\r\n",
		"PUT /v1/env HTTP/1.1\r\nHost: guest\r\nContent-Length: 24\r\n\r\n{\"env\":{\"A\":\"b\\u0000\"}}",
		"PUT /v1/env HTTP/1.1\r\nHost: guest\r\nTransfer-Encoding: chunked\r\n\r\n9\r\n{\"env\":{}\r\n1\r\n}\r\n0\r\n\r\n",
		"PUT /v1/ca HTTP/1.1\r\nHost: guest\r\nContent-Length: 50\r\n\r\n-----BEGIN CERTIFICATE-----\n",
		"POST /v1/exec HTTP/1.1\r\nHost: guest\r\nContent-Length: 2\r\n\r\n{}",
		"POST /v1/exec HTTP/1.1\r\nHost: guest\r\nAccept: text/event-stream\r\nContent-Length: 19\r\n\r\n{\"background\":true}",
		"POST /v1/system/sync HTTP/1.1\r\nHost: guest\r\nContent-Length: 34\r\n\r\n{\"unix_nano\":1,\"entropy\":\"AAAA\"}  ",
		"PUT /v1/files?path=f HTTP/1.1\r\nHost: guest\r\nContent-Length: 100\r\n\r\ncut",
		"DELETE /v1/files?path=%2e%2e/%2e%2e/secret HTTP/1.1\r\nHost: guest\r\n\r\n",
		"POST /v1/procs/-1/kill HTTP/1.1\r\nHost: guest\r\n\r\n",
		"POST /v1/procs/99999999999999999999/kill HTTP/1.1\r\nHost: guest\r\n\r\n",
		"GET /v1/files/list?path=/../root2 HTTP/1.1\r\nHost: guest\r\n\r\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		br := bufio.NewReader(bytes.NewReader(raw))
		r, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		s, checkOutside := fuzzRoot(t)
		defer checkOutside()
		if strings.HasSuffix(r.URL.Path, "/exec") {
			b, err := io.ReadAll(r.Body)
			var req proto.ExecRequest
			json.NewDecoder(bytes.NewReader(b)).Decode(&req)
			if len(req.Cmd) > 0 || req.Shell != "" || err != nil {
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
		w := httptest.NewRecorder()
		s.ControlHandler().ServeHTTP(w, r)
		if w.Code >= 500 {
			t.Errorf("%d %s", w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), fuzzOutside) {
			t.Error("the answer has what is outside the root")
		}
		if st := s.Status(); st.InFlight != 0 || st.Background != 0 {
			t.Errorf("status after the request: %+v", st)
		}
		for k, v := range s.snapshotEnv() {
			if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
				t.Errorf("%q=%q is kept: no command can start with it", k, v)
			}
		}
		if b, err := os.ReadFile(filepath.Join(s.cfg.Root, "work/f")); r.Method == "PUT" && r.ContentLength > int64(len(raw)) && (err != nil || string(b) != "inside") {
			t.Errorf("an upload that was cut replaced the file with %q", b)
		}
	})
}

// FuzzExec: stdin, environment and directory reach the command as given, and
// the streamed answer says the same as the other one.
func FuzzExec(f *testing.F) {
	f.Add("in\x00put\xc3", "KEY", "value", "")
	f.Add("", "A=B", "x", "/etc")
	f.Add("x", "", "x", "../..")
	f.Add("x", "K\x00", "x", "f")
	f.Add("x", "K", "a\x00b", "nowhere")
	f.Add("\u2028\r\n\n", "PATH", "", "sub")
	f.Add("x", "é", "\n", "etc")
	f.Fuzz(func(t *testing.T, stdin, key, val, cwd string) {
		if len(stdin)+len(key)+len(val) > 64<<10 {
			return
		}
		s, checkOutside := fuzzRoot(t)
		defer checkOutside()
		s.cfg.BaseEnv = []string{"PATH=/usr/bin:/bin"}
		srv := transport.HTTPClient(func(context.Context) (net.Conn, error) { return serveOnce(s.ControlHandler()), nil })
		defer srv.CloseIdleConnections()
		c := &Client{Base: "http://guest", HTTP: srv}
		req := proto.ExecRequest{Cmd: []string{"/bin/cat"}, Stdin: stdin, Env: map[string]string{key: val}, Cwd: cwd}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		res, err := c.Exec(ctx, req)
		if err != nil {
			t.Fatalf("exec: %v", err)
		}
		dir := filepath.Join(s.cfg.Root, filepath.FromSlash(oraclePath(cwd)))
		if cwd == "" {
			dir = s.cfg.Workdir
		}
		st, serr := os.Stat(dir)
		wantOK := serr == nil && st.IsDir() && !strings.ContainsRune(key+val, 0)
		if (res.ExitCode == 0) != wantOK || (res.Error == "") != wantOK {
			t.Errorf("exec: %+v, want success %v", res, wantOK)
		}
		if want := string([]rune(stdin)); wantOK && res.Stdout != want {
			t.Errorf("stdout %q, want %q", res.Stdout, want)
		}
		var out, errs strings.Builder
		code, err := c.ExecStream(ctx, req, func(ev proto.ExecEvent) {
			switch ev.Type {
			case "stdout":
				out.WriteString(ev.Data)
			case "error":
				errs.WriteString(ev.Data)
			}
		})
		if err != nil || code != res.ExitCode || out.String() != res.Stdout || errs.String() != res.Error {
			t.Errorf("streamed: %d %q %q (%v), otherwise %+v", code, out.String(), errs.String(), err, res)
		}
	})
}

// serveOnce serves h on one end of an in-memory connection.
func serveOnce(h http.Handler) net.Conn {
	client, server := net.Pipe()
	go (&http.Server{Handler: h}).Serve(&oneConn{conn: server, done: make(chan struct{})})
	return client
}

type oneConn struct {
	conn net.Conn
	once sync.Once
	done chan struct{}
}

func (l *oneConn) Accept() (c net.Conn, err error) {
	l.once.Do(func() { c = l.conn })
	if c == nil {
		<-l.done
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *oneConn) Close() error   { l.once.Do(func() {}); close(l.done); return nil }
func (l *oneConn) Addr() net.Addr { return &net.UnixAddr{} }

// hostileConn is an agent that ignores what it is asked: it sends raw, then
// ends, keeps silent or goes on forever.
type hostileConn struct {
	mu     sync.Mutex
	raw    []byte
	then   byte
	sent   int
	closed chan struct{}
	once   sync.Once
}

func (c *hostileConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	n := copy(p, c.raw[min(c.sent, len(c.raw)):])
	if n == 0 && c.then%3 == 2 && len(c.raw) > 0 && len(p) > 0 {
		for n < len(p) { // the last bytes, over and over
			n += copy(p[n:], c.raw[len(c.raw)-min(8, len(c.raw)):])
		}
	}
	c.sent += n
	c.mu.Unlock()
	if n > 0 {
		select {
		case <-c.closed:
			return 0, net.ErrClosed
		default:
			return n, nil
		}
	}
	if c.then%3 == 0 {
		return 0, io.EOF
	}
	<-c.closed
	return 0, net.ErrClosed
}
func (c *hostileConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *hostileConn) Close() error                     { c.once.Do(func() { close(c.closed) }); return nil }
func (c *hostileConn) LocalAddr() net.Addr              { return &net.UnixAddr{} }
func (c *hostileConn) RemoteAddr() net.Addr             { return &net.UnixAddr{} }
func (c *hostileConn) SetDeadline(time.Time) error      { return nil }
func (c *hostileConn) SetReadDeadline(time.Time) error  { return nil }
func (c *hostileConn) SetWriteDeadline(time.Time) error { return nil }

// FuzzHostileAgent: whatever a sandbox answers, the node's call ends in time,
// reads a bounded amount and reports what isn't an answer as an error.
func FuzzHostileAgent(f *testing.F) {
	for _, s := range []string{
		"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}",
		"HTTP/1.1 200 OK\r\n\r\n{\"in_flight\":-1,\"background\":1e3}",
		"HTTP/1.1 200 OK\r\nContent-Length: 99\r\n\r\n[",
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nffffffffffffffff\r\n",
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n8\r\n[[[[[[[[\r\n",
		"HTTP/1.1 500 no\r\n\r\n{\"error\":\"x\"} ",
		"HTTP/1.1 404 no\r\nContent-Length: 0\r\n\r\n",
		"HTTP/1.1 302 Found\r\nLocation: http://elsewhere/\r\nContent-Length: 0\r\n\r\n",
		"HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 101 Switching Protocols\r\n\r\n",
		"HTTP/1.1 200 OK\r\nA: b\r\nA: b\r\n",
		"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\ndata: {\"type\":\"exit\"}\n\ndata: {}\n",
		"HTTP/1.1 204 No Content\r\n\r\nHTTP/1.1 200 OK\r\n\r\n",
	} {
		for then := range byte(3) {
			f.Add(byte(0), then, []byte(s))
			f.Add(byte(1)+then, then, []byte(s))
		}
	}
	f.Fuzz(func(t *testing.T, call, then byte, raw []byte) {
		var mu sync.Mutex
		var conns []*hostileConn
		dial := func(context.Context) (net.Conn, error) {
			mu.Lock()
			defer mu.Unlock()
			c := &hostileConn{raw: raw, then: then, closed: make(chan struct{})}
			conns = append(conns, c)
			return c, nil
		}
		rt := transport.RoundTripper(dial)
		defer rt.CloseIdleConnections()
		const limit = 1 << 20 // as the node sets it
		c := &Client{Base: "http://guest", HTTP: &http.Client{Transport: rt}, MaxResponse: limit}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		if then%3 == 2 && len(raw) > 0 {
			cancel()
			ctx, cancel = context.WithTimeout(t.Context(), 10*time.Second)
		}
		defer cancel()
		start := time.Now()
		var err error
		switch call % 6 {
		case 0:
			var st proto.GuestStatus
			if st, err = c.Status(ctx); err == nil && !validAnswer(raw, new(proto.GuestStatus)) {
				t.Errorf("status %+v from %q", st, raw)
			}
		case 1:
			err = c.SetEnv(ctx, map[string]string{"A": "b"})
		case 2:
			err = c.SetCA(ctx, []byte("pem"))
		case 3:
			_, err = c.Sync(ctx, proto.SyncRequest{UnixNano: 1})
		case 4:
			var res proto.ExecResult
			if res, err = c.Exec(ctx, proto.ExecRequest{Shell: "x"}); err == nil && !validAnswer(raw, new(proto.ExecResult)) {
				t.Errorf("result %+v from %q", res, raw)
			}
		case 5:
			_, err = c.ReadFile(ctx, "x")
		}
		if d := time.Since(start); d > 8*time.Second {
			t.Errorf("the call took %v (%v)", d, err)
		}
		if err != nil && len(err.Error()) > 1<<20 {
			t.Errorf("an error of %d bytes", len(err.Error()))
		}
		mu.Lock()
		defer mu.Unlock()
		if len(conns) > 12 {
			t.Errorf("%d connections for one call", len(conns))
		}
		for _, c := range conns {
			c.mu.Lock()
			if c.sent > 12<<20+len(raw) { // 10 MiB of headers is net/http's limit
				t.Errorf("read %d MiB of an answer without an end", c.sent>>20)
			}
			c.mu.Unlock()
		}
	})
}

// validAnswer reports whether raw holds a successful answer with a JSON value
// that fits v, possibly after informational ones.
func validAnswer(raw []byte, v any) bool {
	br := bufio.NewReader(io.MultiReader(bytes.NewReader(raw), bytes.NewReader(raw[len(raw)-min(8, len(raw)):])))
	for {
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			return false
		}
		if resp.StatusCode < 200 && resp.StatusCode != 101 {
			continue
		}
		var typeErr *json.UnmarshalTypeError
		return !errors.As(json.NewDecoder(resp.Body).Decode(v), &typeErr) && resp.StatusCode < 400
	}
}

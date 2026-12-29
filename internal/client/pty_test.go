package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/ws"
)

// openers are the two calls that open a WebSocket.
var openers = map[string]func(ctx context.Context, c *Client, id string) error{
	"pty": func(ctx context.Context, c *Client, id string) error {
		p, err := c.OpenPTY(ctx, id, proto.PTYStartRequest{Shell: "sh"})
		if err == nil {
			p.Close()
		}
		return err
	},
	"tunnel": func(ctx context.Context, c *Client, id string) error {
		tun, err := c.OpenTunnel(ctx, id, 22)
		if err == nil {
			tun.Close()
		}
		return err
	},
}

// wsGateway answers every WebSocket with serve.
func wsGateway(t *testing.T, serve func(c *ws.Conn)) *Client {
	t.Helper()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, 2*ptywire.MaxData)
		if err != nil {
			t.Errorf("not a websocket: %v", err)
			return
		}
		defer c.Close(ws.CloseNormal, "")
		serve(c)
	}))
	t.Cleanup(gw.Close)
	return newTestClient(t, gw.URL, nil)
}

func openTestPTY(t *testing.T, c *Client) *PTY {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	p, err := c.OpenPTY(ctx, "sb", proto.PTYStartRequest{Shell: "cat", Rows: 24, Cols: 80})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func TestPTYSession(t *testing.T) {
	const typed = ptywire.MaxData + 5 // more than one frame
	c := wsGateway(t, func(c *ws.Conn) {
		b, text, err := c.Read()
		var req proto.PTYStartRequest
		if err != nil || !text || json.Unmarshal(b, &req) != nil || req.Shell != "cat" || req.Rows != 24 || req.Cols != 80 {
			t.Errorf("start %q %v %v", b, text, err)
		}
		next := func() ptywire.Frame {
			b, _, err := c.Read()
			if err != nil {
				t.Error(err)
				return ptywire.Frame{}
			}
			f, err := ptywire.Parse(b)
			if err != nil {
				t.Error(err)
			}
			return f
		}
		got := 0
		for got < typed {
			f := next()
			if f.Type != ptywire.Stdin || len(f.Data) == 0 {
				t.Errorf("frame %d of %d bytes", f.Type, len(f.Data))
				return
			}
			got += len(f.Data)
		}
		if rows, cols, err := next().Size(); rows != 30 || cols != 100 || err != nil {
			t.Errorf("size %d %d %v", rows, cols, err)
		}
		_ = c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.Stdout, Data: []byte("one ")}))
		_ = c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.Stdout, Data: []byte("two")}))
		_ = c.Write(ptywire.Append(nil, ptywire.ExitFrame(3)))
	})
	p := openTestPTY(t, c)
	if n, err := p.Write(make([]byte, typed)); n != typed || err != nil {
		t.Fatalf("wrote %d, %v", n, err)
	}
	if err := p.Resize(30, 100); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	code, err := p.Run(func(b []byte) error { out.Write(b); return nil })
	if code != 3 || err != nil || out.String() != "one two" {
		t.Errorf("exit %d, %v, output %q", code, err, out.String())
	}
	if n, err := p.Write([]byte("x")); n != 0 || err == nil {
		t.Errorf("after the end: wrote %d, %v", n, err)
	}
}

// A session that ends without an exit code is an error that says why.
func TestPTYEndsBadly(t *testing.T) {
	frame := func(f ptywire.Frame) func(*ws.Conn) {
		return func(c *ws.Conn) { _ = c.Write(ptywire.Append(nil, f)) }
	}
	for name, tc := range map[string]struct {
		serve func(*ws.Conn)
		want  string
	}{
		"the guest's error": {frame(ptywire.Frame{Type: ptywire.Error, Data: []byte("no such shell\n")}), "no such shell"},
		"a reason":          {func(c *ws.Conn) { c.Close(ws.CloseInternal, "the sandbox is gone") }, "the sandbox is gone"},
		"no reason":         {func(*ws.Conn) {}, "the connection to the terminal was lost: websocket closed: 1000 "},
		"not a frame":       {func(c *ws.Conn) { _ = c.Write([]byte("junk")) }, "pty: not a frame"},
		"output refused":    {frame(ptywire.Frame{Type: ptywire.Stdout, Data: []byte("x")}), "the terminal is closed"},
	} {
		t.Run(name, func(t *testing.T) {
			p := openTestPTY(t, wsGateway(t, func(c *ws.Conn) {
				if _, _, err := c.Read(); err != nil {
					t.Error(err)
				}
				tc.serve(c)
			}))
			code, err := p.Run(func([]byte) error { return errors.New("the terminal is closed") })
			if code != -1 || err == nil || err.Error() != tc.want {
				t.Errorf("%d, %v; want %q", code, err, tc.want)
			}
		})
	}
}

// What the gateway would not take is refused before anything is sent.
func TestOpenRefusesBeforeSending(t *testing.T) {
	c := newTestClient(t, "http://127.0.0.1:1", func(cfg *Config) {
		cfg.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Errorf("sent %s", r.URL)
			return nil, errors.New("no")
		})}
	})
	for name, open := range openers {
		for _, id := range []string{"", ".", ".."} {
			if err := open(t.Context(), c, id); err == nil || !strings.Contains(err.Error(), "invalid sandbox id") {
				t.Errorf("%s of %q: %v", name, id, err)
			}
		}
	}
	for _, port := range []int{-1, 0, 65536} {
		if _, err := c.OpenTunnel(t.Context(), "sb", port); err == nil || !strings.Contains(err.Error(), "invalid port") {
			t.Errorf("port %d: %v", port, err)
		}
	}
	for name, req := range map[string]proto.PTYStartRequest{
		"command": {Cmd: []string{"a\xff"}}, "cwd": {Cwd: "\xff"}, "env": {Env: map[string]string{"A": "\xff"}},
	} {
		if _, err := c.OpenPTY(t.Context(), "sb", req); err == nil || !strings.Contains(err.Error(), "not valid UTF-8") {
			t.Errorf("%s: %v", name, err)
		}
	}
	var tl *TooLargeError
	if _, err := c.OpenPTY(t.Context(), "sb", proto.PTYStartRequest{Shell: strings.Repeat("a", MaxExecRequestBytes)}); !errors.As(err, &tl) || tl.Limit != MaxExecRequestBytes {
		t.Errorf("a huge command: %v", err)
	}
}

func TestOpenAnswers(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			t.Errorf("no key in the request to %s", r.URL)
		}
		switch strings.Split(r.URL.Path, "/")[3] {
		case "moved":
			http.Redirect(w, r, "https://other.example/x?key="+testKey, http.StatusMovedPermanently)
		case "busy":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"slow down, `+testKey+`"}`)
		}
	}))
	defer gw.Close()
	c := newTestClient(t, gw.URL, nil)
	for name, open := range openers {
		t.Run(name, func(t *testing.T) {
			if err := open(t.Context(), c, "moved"); err == nil || err.Error() != "the gateway redirects to https://other.example; use that address as the gateway URL" {
				t.Errorf("a redirect: %v", err)
			}
			var ae *APIError
			if err := open(t.Context(), c, "busy"); !errors.As(err, &ae) || ae.StatusCode != 429 || ae.RetryAfter != 7*time.Second || ae.Message != "slow down, [redacted]" {
				t.Errorf("a 429: %+v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := open(ctx, c, "sb"); err != context.Canceled {
				t.Errorf("a context that ended: %v", err)
			}
			broken := newTestClient(t, gw.URL, func(cfg *Config) {
				cfg.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, errors.New("proxy refused " + testKey)
				})}
			})
			if err := open(t.Context(), broken, "sb"); err == nil || !strings.HasSuffix(err.Error(), "proxy refused [redacted]") || !strings.HasPrefix(err.Error(), "open t") {
				t.Errorf("a connection that fails: %v", err)
			}
		})
	}
}

func TestTunnelEndsBadly(t *testing.T) {
	frame := func(f ptywire.Frame) func(*ws.Conn) {
		return func(c *ws.Conn) { _ = c.Write(ptywire.Append(nil, f)) }
	}
	for name, tc := range map[string]struct {
		serve func(*ws.Conn)
		want  string
	}{
		"the guest's error": {frame(ptywire.Frame{Type: ptywire.TCPError, Data: []byte("connection refused\n")}), "connection refused"},
		"a reason":          {func(c *ws.Conn) { c.Close(ws.CloseInternal, "the sandbox is gone") }, "the sandbox is gone"},
		"no reason":         {func(*ws.Conn) {}, "the connection to the tunnel was lost: websocket closed: 1000 "},
		"not a frame":       {func(c *ws.Conn) { _ = c.Write([]byte("junk")) }, "pty: not a frame"},
		"a terminal's":      {frame(ptywire.ExitFrame(0)), "tunnel: not a frame of the sandbox's side"},
	} {
		t.Run(name, func(t *testing.T) {
			tun, err := wsGateway(t, tc.serve).OpenTunnel(t.Context(), "sb", 22)
			if err != nil {
				t.Fatal(err)
			}
			defer tun.Close()
			if n, err := tun.Read(make([]byte, 10)); n != 0 || err == nil || err.Error() != tc.want {
				t.Errorf("read %d, %v; want %q", n, err, tc.want)
			}
			if err := tun.Wait(); err == nil || err.Error() != tc.want {
				t.Errorf("wait: %v; want %q", err, tc.want)
			}
		})
	}
}

// Data after the sandbox's own end is a broken tunnel, and what the client then
// writes fails with that and not with a closed connection.
func TestTunnelDataAfterItsEnd(t *testing.T) {
	for name, f := range map[string]struct {
		frame ptywire.Frame
		want  string
	}{
		"data":     {ptywire.Frame{Type: ptywire.TCPData, Data: []byte("x")}, "tunnel: the sandbox's side sent after its end"},
		"an error": {ptywire.Frame{Type: ptywire.TCPError, Data: []byte("reset \n")}, "reset"},
	} {
		t.Run(name, func(t *testing.T) {
			tun := openEnded(t, fakeTunnelGateway(t, func(c *ws.Conn) {
				_ = c.Write(ptywire.Append(nil, f.frame))
				_, _, _ = c.Read()
			}))
			if err := tun.Wait(); err == nil || err.Error() != f.want {
				t.Fatalf("wait: %v; want %q", err, f.want)
			}
			// Wait may return just before the connection closes.
			var err error
			for limit := time.Now().Add(10 * time.Second); err == nil && time.Now().Before(limit); time.Sleep(time.Millisecond) {
				_, err = tun.Write([]byte("y"))
			}
			if err == nil || err.Error() != f.want {
				t.Errorf("write: %v; want %q", err, f.want)
			}
			if err := tun.CloseWrite(); err == nil || err.Error() != f.want {
				t.Errorf("close write: %v; want %q", err, f.want)
			}
			if err := tun.CloseWrite(); err != nil {
				t.Errorf("the second close write: %v", err)
			}
			if _, err := tun.Write([]byte("z")); err == nil || !strings.Contains(err.Error(), "after CloseWrite") {
				t.Errorf("write after close write: %v", err)
			}
		})
	}
}

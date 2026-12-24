package node

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"
)

// answerConn answers raw to whatever it is asked and hangs up.
type answerConn struct{ r io.Reader }

func (c answerConn) Read(p []byte) (int, error)     { return c.r.Read(p) }
func (answerConn) Write(p []byte) (int, error)      { return len(p), nil }
func (answerConn) Close() error                     { return nil }
func (answerConn) LocalAddr() net.Addr              { return &net.UnixAddr{} }
func (answerConn) RemoteAddr() net.Addr             { return &net.UnixAddr{} }
func (answerConn) SetDeadline(time.Time) error      { return nil }
func (answerConn) SetReadDeadline(time.Time) error  { return nil }
func (answerConn) SetWriteDeadline(time.Time) error { return nil }

// finalRecorder keeps the final answer: ResponseRecorder takes the first
// informational one for it.
type finalRecorder struct{ *httptest.ResponseRecorder }

func (w finalRecorder) WriteHeader(code int) {
	if code < 100 || code > 199 || code == 101 {
		w.ResponseRecorder.WriteHeader(code)
	}
}

// FuzzHostileAnswer: whatever a sandbox answers on its control or preview
// port, the node passes on an answer or says it got none; it never panics.
func FuzzHostileAnswer(f *testing.F) {
	for _, s := range []string{
		"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok",
		"HTTP/1.1 020 OK\r\nContent-Length: 2\r\n\r\nok",
		"HTTP/1.1 000 \r\n\r\n",
		"HTTP/1.1 999 x\r\nContent-Length: 0\r\n\r\n",
		"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: upgrade\r\n\r\nx",
		"HTTP/1.1 103 Early Hints\r\nLink: <a>\r\n\r\nHTTP/1.1 200 OK\r\nTrailer: X\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\r\n0\r\nX: y\r\n\r\n",
		"HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\ncut",
		"HTTP/1.1 304 Not Modified\r\nContent-Length: 20\r\n\r\n",
		"not http",
		"",
	} {
		f.Add(false, []byte(s))
		f.Add(true, []byte(s))
	}
	n, rt := newHookNode(f, Config{})
	mustCreate(f, n, "sb1")
	e, err := n.lock("sb1")
	if err != nil {
		f.Fatal(err)
	}
	e.op.Unlock()
	h := n.Handler()
	f.Fuzz(func(t *testing.T, preview bool, raw []byte) {
		rt.dial = func(context.Context) (net.Conn, error) { return answerConn{bytes.NewReader(raw)}, nil }
		e.guestRT.CloseIdleConnections() // they lead to the real guest
		path := "/internal/v1/sandboxes/sb1/guest/v1/status"
		if preview {
			path = "/internal/v1/sandboxes/sb1/preview/3000/"
		}
		w := finalRecorder{httptest.NewRecorder()}
		w.Code = 0
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil).WithContext(ctx))
		if w.Code < 200 {
			t.Errorf("answered with %d", w.Code)
		}
		if w.Code != 502 && w.Body.Len() > len(raw) {
			t.Errorf("%d bytes from an answer of %d", w.Body.Len(), len(raw))
		}
		if ctx.Err() != nil {
			t.Error("the answer took more than 10 s")
		}
	})
}

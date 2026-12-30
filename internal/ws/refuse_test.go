package ws

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const goodKey = "dGhlIHNhbXBsZSBub25jZQ=="

func upgradeRequest(change func(*http.Request)) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", goodKey)
	if change != nil {
		change(r)
	}
	return r
}

// What cannot become a WebSocket gets a plain answer that says why.
func TestAcceptRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*http.Request)
		status int
		header string
		value  string
	}{
		"HTTP/2":        {func(r *http.Request) { r.ProtoMajor, r.ProtoMinor = 2, 0 }, http.StatusHTTPVersionNotSupported, "", ""},
		"no upgrade":    {func(r *http.Request) { r.Header.Del("Upgrade") }, http.StatusUpgradeRequired, "Upgrade", "websocket"},
		"old version":   {func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "8") }, http.StatusUpgradeRequired, "Sec-WebSocket-Version", "13"},
		"no key":        {func(r *http.Request) { r.Header.Del("Sec-WebSocket-Key") }, http.StatusBadRequest, "", ""},
		"not base64":    {func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "?") }, http.StatusBadRequest, "", ""},
		"short key":     {func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "YWJj") }, http.StatusBadRequest, "", ""},
		"no connection": {nil, http.StatusInternalServerError, "", ""}, // the recorder has none to hand over
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, err := Accept(w, upgradeRequest(tc.change), 10)
			if err == nil || c != nil {
				t.Fatalf("accepted: %v", err)
			}
			if w.Code != tc.status || tc.header != "" && w.Header().Get(tc.header) != tc.value {
				t.Errorf("answer %d %v, want %d", w.Code, w.Header(), tc.status)
			}
		})
	}
}

// A server that answers anything else than a proper 101 is not a WebSocket.
func TestDialRefuses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/no" {
			http.Error(w, "not here", http.StatusNotFound)
			return
		}
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept("another key")+"\r\n\r\n")
	}))
	defer srv.Close()
	if _, err := Dial(t.Context(), &http.Transport{}, srv.URL, nil, 10); err == nil || !strings.Contains(err.Error(), "did not accept") {
		t.Errorf("the accept of another key: %v", err)
	}
	var se *StatusError
	_, err := Dial(t.Context(), &http.Transport{}, srv.URL+"/no", nil, 10)
	if !errors.As(err, &se) || se.Error() != "websocket: 404 Not Found" {
		t.Fatalf("a 404: %v", err)
	}
	defer se.Response.Body.Close()
	if b, _ := io.ReadAll(se.Response.Body); string(b) != "not here\n" {
		t.Errorf("the caller gets the body %q", b)
	}
	if _, err := Dial(t.Context(), &http.Transport{}, "http://[", nil, 10); err == nil {
		t.Error("dialed what is no URL")
	}
	srv.Close()
	if _, err := Dial(t.Context(), &http.Transport{}, srv.URL, nil, 10); err == nil {
		t.Errorf("a server that is gone: %v", err)
	}
}

// Frames that break the protocol end the connection with the code for it.
func TestReadRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string // unmasked, as a server sends
		code int
		says string
	}{
		"a message inside another": {"\x02\x01a\x82\x01b", CloseProtocol, "a message inside another"},
		"nothing to continue":      {"\x80\x01a", CloseProtocol, "nothing to continue"},
		"unknown opcode":           {"\x83\x01a", CloseProtocol, "unknown opcode"},
		"not UTF-8":                {"\x81\x01\xff", 1007, "not UTF-8"},
		"reserved bits":            {"\xc2\x01a", CloseProtocol, "bad frame"},
		"masked by the server":     {"\x82\x81\x00\x00\x00\x00a", CloseProtocol, "bad frame"},
		"a ping in pieces":         {"\x09\x01a", CloseProtocol, "bad frame"},
		"a long ping":              {"\x89\x7e\x00\x7e", CloseProtocol, "bad frame"},
		"pieces over the limit":    {"\x02\x06abcdef\x80\x05abcde", CloseTooBig, "too big"},
		"a huge length":            {"\x82\x7f\xff\xff\xff\xff\xff\xff\xff\xff", CloseTooBig, "too big"},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := net.Pipe()
			defer b.Close()
			_ = b.SetDeadline(time.Now().Add(10 * time.Second))
			go func() { _, _ = io.WriteString(b, tc.in) }()
			sent := make(chan []byte, 1)
			go func() { got, _ := io.ReadAll(b); sent <- got }()
			msg, _, err := newConn(bufio.NewReader(a), a, true, 10).Read()
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("got %q, %v; want %q", msg, err, tc.says)
			}
			// 0x88, masked length, 4 bytes of mask, then the code.
			got := <-sent
			if len(got) < 8 || got[0] != 0x88 {
				t.Fatalf("no goodbye: %q", got)
			}
			if code := int(got[6]^got[2])<<8 | int(got[7]^got[3]); code != tc.code {
				t.Errorf("closed with %d, want %d", code, tc.code)
			}
		})
	}
}

// A connection cut anywhere inside a frame is an error, never a message.
func TestReadCutShort(t *testing.T) {
	for name, tc := range map[string]struct {
		in     string
		client bool
	}{
		"nothing":        {"", true},
		"header":         {"\x82", true},
		"16-bit length":  {"\x82\x7e\x00", true},
		"64-bit length":  {"\x82\x7f\x00\x00\x00", true},
		"mask":           {"\x82\x81\x00\x00", false},
		"payload":        {"\x82\x03ab", true},
		"second piece":   {"\x02\x01a\x80", true},
		"after a pong":   {"\x8a\x00", true},
		"after a ping":   {"\x89\x00", true},
		"payload masked": {"\x82\x83\x00\x00\x00\x00ab", false},
	} {
		c := newConn(bufio.NewReader(strings.NewReader(tc.in)), nopConn{}, tc.client, 1000)
		if msg, _, err := c.Read(); err != io.EOF && err != io.ErrUnexpectedEOF {
			t.Errorf("%s: %q, %v", name, msg, err)
		}
	}
}

type nopConn struct{}

func (nopConn) Read([]byte) (int, error)    { return 0, io.EOF }
func (nopConn) Write(p []byte) (int, error) { return len(p), nil }
func (nopConn) Close() error                { return nil }

// A goodbye without a code is 1005, and after one nothing more is sent.
func TestCloseWithoutCode(t *testing.T) {
	c := newConn(bufio.NewReader(strings.NewReader("\x88\x00")), nopConn{}, true, 10)
	_, _, err := c.Read()
	var ce *CloseError
	if !errors.As(err, &ce) || ce.Code != 1005 || ce.Reason != "" || ce.Error() != "websocket closed: 1005 " {
		t.Fatalf("err = %v", err)
	}
	if err := c.Write([]byte("x")); err == nil {
		t.Error("wrote after the goodbye")
	}
	// A ping that comes when the goodbye was sent cannot be answered.
	c = newConn(bufio.NewReader(strings.NewReader("\x89\x00\x82\x01a")), nopConn{}, true, 10)
	c.Close(CloseNormal, "")
	if msg, _, err := c.Read(); err == nil {
		t.Errorf("read %q", msg)
	}
}

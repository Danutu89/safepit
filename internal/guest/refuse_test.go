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
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/Danutu89/safepit/internal/proto"
)

func ask(s *Server, method, path string, body io.Reader) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.ControlHandler().ServeHTTP(w, httptest.NewRequest(method, path, body))
	return w
}

// What the agent can't read or doesn't have, it refuses, and stays as it was.
func TestGuestRefuses(t *testing.T) {
	s, c := newTestGuest(t)
	for _, tc := range []struct {
		route, body string
		code        int
	}{
		{"POST /v1/exec", "{", http.StatusBadRequest},
		{"POST /v1/exec", "{}", http.StatusBadRequest},
		{"POST /v1/system/trim", "{", http.StatusBadRequest},
		{"POST /v1/system/trim", `{"limit_ms":-1}`, http.StatusBadRequest},
		{"POST /v1/system/grow", "{", http.StatusBadRequest},
		{"POST /v1/identity", "{", http.StatusBadRequest},
		{"POST /v1/identity", `{"hostname":"-a"}`, http.StatusBadRequest},
		{"POST /v1/identity", `{"hostname":"a"}`, http.StatusBadRequest},
		{"POST /v1/identity", `{"hostname":"a","unix_nano":1,"entropy":"AA=="}`, http.StatusBadRequest},
		{"GET /v1/procs/x/log", "", http.StatusBadRequest},
		{"GET /v1/procs/1/log?offset=-1", "", http.StatusBadRequest},
		{"GET /v1/procs/999999/log", "", http.StatusNotFound},
		{"GET /v1/files?path=gone", "", http.StatusNotFound},
		{"GET /v1/files?path=.", "", http.StatusBadRequest},
		{"GET /v1/files/list?path=gone", "", http.StatusNotFound},
	} {
		method, path, _ := strings.Cut(tc.route, " ")
		if w := ask(s, method, path, strings.NewReader(tc.body)); w.Code != tc.code || !strings.Contains(w.Body.String(), `"error"`) {
			t.Errorf("%s %s: %d %s, want %d", tc.route, tc.body, w.Code, w.Body, tc.code)
		}
	}
	// An agent that has its environment takes no second identity.
	whole := `{"hostname":"a","unix_nano":1,"entropy":"` + strings.Repeat("A", 44) + `"}`
	if w := ask(s, "POST", "/v1/identity", strings.NewReader(whole)); w.Code != http.StatusConflict {
		t.Errorf("a second identity: %d %s", w.Code, w.Body)
	}
	if res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "echo $SAFEPIT_TEST"}); err != nil || res.Stdout != "1\n" {
		t.Errorf("after all that: %+v, %v", res, err)
	}
}

// Without its directory a background command has no place for its output: it
// doesn't start.
func TestBackgroundWithoutAPlaceForItsLog(t *testing.T) {
	s, c := newTestGuest(t)
	if err := os.RemoveAll(s.cfg.StateDir); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(s.cfg.Root, "ran")
	_, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "touch " + mark, Background: true})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusInternalServerError {
		t.Errorf("err %v, want a 500", err)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("the command ran")
	}
	// One that a client waits for has its answer all the same, and isn't let go
	// before its end: its output would be lost.
	res, err := c.Exec(t.Context(), proto.ExecRequest{Shell: "sleep 0.3; echo end", WaitMs: 1})
	if err != nil || res.Running || res.Stdout != "end\n" {
		t.Errorf("%+v, %v", res, err)
	}
}

// A program that isn't there is an answer, not a process.
func TestBackgroundThatDoesNotStart(t *testing.T) {
	s, c := newTestGuest(t)
	res, err := c.Exec(t.Context(), proto.ExecRequest{Cmd: []string{"/not/there"}, Background: true})
	if err != nil || res.ExitCode != -1 || res.Error == "" || res.PID != 0 {
		t.Errorf("%+v, %v", res, err)
	}
	if left, _ := os.ReadDir(s.cfg.StateDir); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestAuthBundleThatIsCutOrTooBig(t *testing.T) {
	_, c, root := authGuest(t)
	// By hand: net/http sends no request whose length is wrong.
	put := func(length, body string) int {
		conn, err := net.Dial("tcp", strings.TrimPrefix(c.Base, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(conn, "PUT /v1/auth-bundle HTTP/1.1\r\nHost: guest\r\n"+length+"\r\n\r\n"+body)
		_ = conn.(*net.TCPConn).CloseWrite()
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := put("Transfer-Encoding: chunked", "1\r\nx\r\n0\r\n\r\n"); code != http.StatusRequestEntityTooLarge {
		t.Errorf("of no length: %d", code)
	}
	if code := put("Content-Length: 1099511627776", "x"); code != http.StatusRequestEntityTooLarge {
		t.Errorf("too big: %d", code)
	}
	if code := put("Content-Length: 100", "secret-start"); code != http.StatusBadRequest {
		t.Errorf("cut: %d", code)
	}
	if found := onDisk(t, root, "secret-start"); len(found) != 0 {
		t.Errorf("a part of it is in %v", found)
	}
}

func TestImport(t *testing.T) {
	s, _ := newTestGuest(t)
	if w := ask(s, "POST", "/v1/import", strings.NewReader("this is no tar, not at all")); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "tar") {
		t.Errorf("no tar: %d %s", w.Code, w.Body)
	}
}

// Queries that are cut, are answers, or ask for something else than a name.
func TestTransparentNamesOfBrokenQueries(t *testing.T) {
	names := newNameTable(nameCount)
	good := dnsQuery(t, "a.test.", dnsmessage.TypeA)
	response := bytes.Clone(good)
	response[2] |= 0x80
	for what, q := range map[string][]byte{"nothing": nil, "a cut header": good[:11], "an answer": response} {
		if got := names.answer(q); got != nil {
			t.Errorf("%s was answered: %x", what, got)
		}
	}
	otherOp := bytes.Clone(good)
	otherOp[2] |= 2 << 3 // STATUS
	two := bytes.Clone(good)
	two[5] = 2
	otherClass := bytes.Clone(good)
	otherClass[len(otherClass)-1] = 3 // CHAOS
	for what, tc := range map[string]struct {
		query []byte
		want  dnsmessage.RCode
	}{
		"a cut question":     {good[:len(good)-3], dnsmessage.RCodeFormatError},
		"two questions":      {two, dnsmessage.RCodeFormatError},
		"another operation":  {otherOp, dnsmessage.RCodeNotImplemented},
		"another class":      {otherClass, dnsmessage.RCodeRefused},
		"a record of a mail": {dnsQuery(t, "a.test.", dnsmessage.TypeMX), dnsmessage.RCodeNotImplemented},
	} {
		var p dnsmessage.Parser
		h, err := p.Start(names.answer(tc.query))
		if err != nil || !h.Response || h.RCode != tc.want {
			t.Errorf("%s: %+v, %v; want %v", what, h, err, tc.want)
		}
	}
}

// The proxy goes away, or says something that isn't HTTP: an error, in time.
func TestDialConnectToABrokenProxy(t *testing.T) {
	for what, says := range map[string]string{"nothing": "", "no HTTP": "SSH-2.0-x\r\n", "a cut answer": "HTTP/1.1 200"} {
		dial := func(context.Context) (net.Conn, error) {
			host, guest := net.Pipe()
			go func() {
				buf := make([]byte, 1<<10)
				_, _ = host.Read(buf)
				_, _ = io.WriteString(host, says)
				host.Close()
			}()
			return guest, nil
		}
		if c, err := dialConnect(t.Context(), "a.test:443", dial); err == nil {
			c.Close()
			t.Errorf("%s: a connection", what)
		}
	}
	failed := errors.New("no proxy")
	if _, err := dialConnect(t.Context(), "a.test:443", func(context.Context) (net.Conn, error) { return nil, failed }); !errors.Is(err, failed) {
		t.Errorf("err %v", err)
	}
}

// Without a way out a program sees its connection fail, not an empty answer.
func TestEgressForwarderResetsWhatItCantForward(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	connected := make(chan struct{}) // otherwise the reset may be the answer to connect
	f := NewEgressForwarder(ln, func(context.Context) (net.Conn, error) {
		<-connected
		return nil, errors.New("no host")
	})
	defer f.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	close(connected)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if b, err := io.ReadAll(c); !errors.Is(err, syscall.ECONNRESET) || len(b) != 0 {
		t.Errorf("read %q, %v; want a reset", b, err)
	}
}

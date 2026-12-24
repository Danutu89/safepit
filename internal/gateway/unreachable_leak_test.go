package gateway

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.b.String()
	b.b.Reset()
	return s
}

// Where a node listens is the operator's business: a client is told that the
// node cannot be reached, the address and the cause go to the log.
func TestNodeAddressStaysInTheLog(t *testing.T) {
	st := store.NewMemory()
	log := &syncBuffer{}
	s := newTestServer(t, st, func(c *Config) { c.Logger = slog.New(slog.NewTextHandler(log, nil)) })
	if err := st.UpsertTemplate(t.Context(), store.Template{ID: "base"}); err != nil {
		t.Fatal(err)
	}
	s.addSandbox("sb1", "a")
	closed := s.addNode(http.NotFoundHandler())
	closed.Close()
	// The second node takes the request and drops the connection half way
	// through its answer.
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n{"))
		c.(*net.TCPConn).SetLinger(0)
		c.Close()
	}))
	defer cut.Close()

	preview := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "http://8080-sb1.safepit.test.local/", nil))
		return w
	}
	relay := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/relay/n1/internal/v1/sandboxes/sb1", nil)
		r.Header.Set(headerClusterSecret, s.clusterSecret)
		s.relayHandler().ServeHTTP(w, r)
		return w
	}
	api := func(method, path, body string) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder {
			return s.call(context.Background(), "a", method, path, body)
		}
	}
	tool := func(name, args string) func() *httptest.ResponseRecorder {
		return api("POST", "/mcp/sb1", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	}
	both := map[string]func() *httptest.ResponseRecorder{
		"create":         api("POST", "/v1/sandboxes", `{}`),
		"pause":          api("POST", "/v1/sandboxes/sb1/pause", ``),
		"fork":           api("POST", "/v1/sandboxes/sb1/fork", ``),
		"mcp exec":       tool("exec", `{"command":"true"}`),
		"mcp list_files": tool("list_files", `{}`),
		"mcp read_file":  tool("read_file", `{"path":"x"}`),
	}
	onlyClosed := map[string]func() *httptest.ResponseRecorder{
		"exec":           api("POST", "/v1/sandboxes/sb1/exec", `{"cmd":["true"]}`),
		"files":          api("GET", "/v1/sandboxes/sb1/files/list?path=.", ``),
		"egress":         api("PUT", "/v1/sandboxes/sb1/egress", `{}`),
		"destroy":        api("DELETE", "/v1/sandboxes/sb1", ``),
		"mcp write_file": tool("write_file", `{"path":"x","content":"y"}`),
		"preview":        preview,
		"relay":          relay,
	}
	run := func(kind, url string, calls map[string]func() *httptest.ResponseRecorder) {
		addr := strings.TrimPrefix(url, "http://")
		s.nodes.put(s.newNodeConn("n1", "tok", url))
		for name, f := range calls {
			log.take()
			w := f()
			body, logged := w.Body.String(), log.take()
			if strings.Contains(body, "127.0.0.1") {
				t.Errorf("%s node, %s: %d answer shows an address: %s", kind, name, w.Code, body)
			}
			if !strings.Contains(body, "node unreachable") {
				t.Errorf("%s node, %s: %d %s, want \"node unreachable\"", kind, name, w.Code, body)
			}
			if !strings.Contains(logged, addr) {
				t.Errorf("%s node, %s: the log does not say which address failed: %s", kind, name, logged)
			}
		}
	}
	run("closed", closed.URL, both)
	run("closed", closed.URL, onlyClosed)
	run("cut", cut.URL, both)
}

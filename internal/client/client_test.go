package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const testKey = "sp_test_secret_key_123"

func newTestClient(t *testing.T, base string, mutate func(*Config)) *Client {
	t.Helper()
	cfg := Config{BaseURL: base, APIKey: testKey}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A state this client does not know passes through, and using a lost sandbox
// gives the server's explanation.
func TestLostAndUnknownStates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `[{"id":"sb1","state":"lost"},{"id":"sb2","state":"from-the-future"}]`)
			return
		}
		w.WriteHeader(http.StatusGone)
		fmt.Fprint(w, `{"error":"sandbox sb1 was lost"}`)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, nil)
	list, err := c.ListSandboxes(t.Context())
	if err != nil || len(list) != 2 || list[0].State != proto.StateLost || list[1].State != "from-the-future" {
		t.Fatalf("list: %+v, %v", list, err)
	}
	_, err = c.Exec(t.Context(), "sb1", proto.ExecRequest{Shell: "true"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusGone || ae.Message != "sandbox sb1 was lost" {
		t.Fatalf("exec on a lost sandbox: %v", err)
	}
}

func TestTypedErrorsAndRedaction(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":"sandbox not found"}`)
		case 1:
			w.WriteHeader(400)
			fmt.Fprintf(w, `{"error":"bad key %s"}`, testKey)
		case 2:
			w.WriteHeader(502)
			fmt.Fprint(w, "upstream bad")
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, nil)

	_, err := c.GetSandbox(context.Background(), "sb1")
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 404 || ae.Message != "sandbox not found" {
		t.Fatalf("want typed 404, got %v", err)
	}
	if strings.Contains(err.Error(), testKey) || !strings.Contains(err.Error(), "404") {
		t.Fatalf("bad 404 error: %q", err.Error())
	}

	mode.Store(1)
	_, err = c.ListSandboxes(context.Background())
	if !errors.As(err, &ae) || ae.StatusCode != 400 {
		t.Fatalf("want typed 400, got %v", err)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatalf("key leaked in error: %q", err.Error())
	}
	if !strings.Contains(ae.Message, "[redacted]") {
		t.Fatalf("server message not redacted: %q", ae.Message)
	}

	mode.Store(2)
	_, err = c.ListSandboxes(context.Background())
	if !errors.As(err, &ae) || ae.StatusCode != 502 || ae.Message != "upstream bad" {
		t.Fatalf("want typed 502 with body, got %v", err)
	}

	// Transport error: wrapped url.Error, no key anywhere.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	c2 := newTestClient(t, deadURL, nil)
	_, err = c2.ListSandboxes(context.Background())
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Fatalf("want url.Error, got %T %v", err, err)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatalf("key leaked in transport error: %v", err)
	}

	// Context cancellation.
	block := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-block:
		}
	}))
	defer slow.Close()
	defer close(block)
	c3 := newTestClient(t, slow.URL, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c3.ListSandboxes(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatalf("key leaked on cancel: %v", err)
	}
}

func TestRetryAfterAndBounds(t *testing.T) {
	var hits atomic.Int32
	var retryAfter atomic.Value
	retryAfter.Store("2")
	var bodySeen atomic.Value
	var always429 atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if r.Method == http.MethodPost && n >= 3 {
			b, _ := io.ReadAll(r.Body)
			bodySeen.Store(string(b))
		}
		if always429.Load() || n <= 2 {
			w.Header().Set("Retry-After", retryAfter.Load().(string))
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":"rate limit exceeded for API key"}`)
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(201)
			fmt.Fprint(w, `{"id":"sb1","state":"running"}`)
			return
		}
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, func(cfg *Config) { cfg.MaxRetries = 2 })
	var sleeps []time.Duration
	c.sleep = func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	if _, err := c.ListSandboxes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 3 {
		t.Fatalf("want 3 hits, got %d", hits.Load())
	}
	if len(sleeps) != 2 || sleeps[0] != 2*time.Second || sleeps[1] != 2*time.Second {
		t.Fatalf("want sleeps [2s 2s], got %v", sleeps)
	}

	// POST retried on 429 replays the body unchanged.
	hits.Store(0)
	sleeps = nil
	if _, err := c.CreateSandbox(context.Background(), proto.CreateSandboxRequest{Template: "base", Env: map[string]string{"A": "1"}}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 3 || bodySeen.Load() == nil {
		t.Fatalf("POST replay failed: hits=%d body=%v", hits.Load(), bodySeen.Load())
	}
	var got proto.CreateSandboxRequest
	if err := json.Unmarshal([]byte(bodySeen.Load().(string)), &got); err != nil || got.Template != "base" || got.Env["A"] != "1" {
		t.Fatalf("replayed body wrong: %q %v", bodySeen.Load(), err)
	}

	// Bounded retries: always 429.
	always429.Store(true)
	hits.Store(0)
	sleeps = nil
	retryAfter.Store("1")
	_, err := c.ListSandboxes(context.Background())
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 429 || ae.RetryAfter != time.Second {
		t.Fatalf("want 429 after retries, got %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("want 3 bounded attempts, got %d", hits.Load())
	}
	if len(sleeps) != 2 {
		t.Fatalf("want 2 sleeps, got %v", sleeps)
	}

	// Retries disabled.
	always429.Store(false)
	cOff := newTestClient(t, srv.URL, func(cfg *Config) { cfg.MaxRetries = -1 })
	var offSleeps int
	cOff.sleep = func(ctx context.Context, d time.Duration) error { offSleeps++; return nil }
	hits.Store(0)
	_, err = cOff.ListSandboxes(context.Background())
	if !errors.As(err, &ae) || ae.StatusCode != 429 || hits.Load() != 1 || offSleeps != 0 {
		t.Fatalf("disabled retries: err=%v hits=%d sleeps=%d", err, hits.Load(), offSleeps)
	}

	// Retry-After longer than MaxRetryWait: do not retry early.
	always429.Store(false)
	cCap := newTestClient(t, srv.URL, func(cfg *Config) {
		cfg.MaxRetries = 2
		cfg.MaxRetryWait = time.Second
	})
	var capSleeps int
	cCap.sleep = func(ctx context.Context, d time.Duration) error { capSleeps++; return nil }
	retryAfter.Store("5")
	hits.Store(0)
	_, err = cCap.ListSandboxes(context.Background())
	if !errors.As(err, &ae) || ae.StatusCode != 429 || ae.RetryAfter != 5*time.Second {
		t.Fatalf("want 429 with 5s RetryAfter, got %v", err)
	}
	if hits.Load() != 1 || capSleeps != 0 {
		t.Fatalf("must not retry early: hits=%d sleeps=%d", hits.Load(), capSleeps)
	}

	// Missing Retry-After: bounded exponential backoff.
	cBack := newTestClient(t, srv.URL, func(cfg *Config) { cfg.MaxRetries = 2 })
	var backSleeps []time.Duration
	cBack.sleep = func(ctx context.Context, d time.Duration) error {
		backSleeps = append(backSleeps, d)
		return nil
	}
	retryAfter.Store("")
	// Empty Retry-After header means absent; the handler still sends "".
	hits.Store(0)
	if _, err := cBack.ListSandboxes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(backSleeps) != 2 || backSleeps[0] != 200*time.Millisecond || backSleeps[1] != 400*time.Millisecond {
		t.Fatalf("backoff sleeps: %v", backSleeps)
	}
}

func TestNoRetryAfterRequestMayHaveReachedServer(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
		fmt.Fprint(w, `{"error":"boom"}`)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, func(cfg *Config) { cfg.MaxRetries = 3 })
	sleeps := 0
	c.sleep = func(ctx context.Context, d time.Duration) error { sleeps++; return nil }
	_, err := c.CreateSandbox(context.Background(), proto.CreateSandboxRequest{Template: "base"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 500 {
		t.Fatalf("want 500, got %v", err)
	}
	if hits.Load() != 1 || sleeps != 0 {
		t.Fatalf("non-idempotent call must not be retried after 500: hits=%d sleeps=%d", hits.Load(), sleeps)
	}
}

func TestRetryRespectsContextCancellation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(429)
		fmt.Fprint(w, `{"error":"slow down"}`)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, func(cfg *Config) { cfg.MaxRetries = 2; cfg.MaxRetryWait = 10 * time.Second })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel once the client is in its retry wait, not after a fixed time: on
	// a busy machine that could come before the first request.
	c.sleep = func(ctx context.Context, d time.Duration) error {
		time.AfterFunc(10*time.Millisecond, cancel)
		return sleepCtx(ctx, d)
	}
	start := time.Now()
	_, err := c.ListSandboxes(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("retry wait ignored context cancellation: took %v", time.Since(start))
	}
	if hits.Load() != 1 {
		t.Fatalf("want 1 hit before cancel, got %d", hits.Load())
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	if d, ok := parseRetryAfter("3", now); !ok || d != 3*time.Second {
		t.Fatalf("seconds: %v %v", d, ok)
	}
	if d, ok := parseRetryAfter("Wed, 21 Dec 2026 12:00:05 GMT", now); !ok || d != 5*time.Second {
		t.Fatalf("http date: %v %v", d, ok)
	}
	if d, ok := parseRetryAfter("Wed, 21 Dec 2026 11:59:00 GMT", now); !ok || d != 0 {
		t.Fatalf("past date: %v %v", d, ok)
	}
	if _, ok := parseRetryAfter("", now); ok {
		t.Fatal("empty header must be absent")
	}
	if _, ok := parseRetryAfter("soon", now); ok {
		t.Fatal("garbage header must be absent")
	}
	if _, ok := parseRetryAfter("-1", now); ok {
		t.Fatal("negative header must be absent")
	}
}

func TestRedirectDoesNotForwardKeyAcrossHosts(t *testing.T) {
	var mu sync.Mutex
	var otherAuth, otherKey []string
	var otherPath string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		otherAuth = append(otherAuth, r.Header.Get("Authorization"))
		otherKey = append(otherKey, r.Header.Get("X-API-Key"))
		otherPath = r.URL.Path
		mu.Unlock()
		fmt.Fprint(w, `{"id":"abc","state":"running"}`)
	}))
	defer other.Close()

	var firstAuth string
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstAuth = r.Header.Get("Authorization")
		http.Redirect(w, r, other.URL+"/v1/sandboxes/abc", http.StatusFound)
	}))
	defer first.Close()

	c := newTestClient(t, first.URL, nil)
	sb, err := c.GetSandbox(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	if sb.ID != "abc" || firstAuth != "Bearer "+testKey {
		t.Fatalf("first host: id=%q auth=%q", sb.ID, firstAuth)
	}
	mu.Lock()
	defer mu.Unlock()
	if otherPath != "/v1/sandboxes/abc" || len(otherAuth) != 1 || otherAuth[0] != "" || otherKey[0] != "" {
		t.Fatalf("key forwarded to other host: path=%q auth=%v api-key=%v", otherPath, otherAuth, otherKey)
	}

	// A redirect on the same host keeps the key.
	var sameAuth string
	var same *httptest.Server
	same = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sandboxes/abc" {
			http.Redirect(w, r, "/v1/sandboxes/final", http.StatusFound)
			return
		}
		sameAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"id":"final","state":"running"}`)
	}))
	defer same.Close()
	c2 := newTestClient(t, same.URL, nil)
	sb, err = c2.GetSandbox(context.Background(), "abc")
	if err != nil || sb.ID != "final" {
		t.Fatalf("same-host redirect: %v %v", sb, err)
	}
	if sameAuth != "Bearer "+testKey {
		t.Fatalf("same-host redirect lost key: %q", sameAuth)
	}
}

func TestExecStreamSplitChunksAndLongLines(t *testing.T) {
	long := strings.Repeat("a", 200000)
	events := []proto.ExecEvent{
		{Type: "stdout", Data: "hello "},
		{Type: "stderr", Data: "warn\n"},
		{Type: "stdout", Data: long},
		{Type: "stdout", Data: "salut ✓\n"},
		{Type: "exit", ExitCode: 7},
	}
	var stream bytes.Buffer
	for _, ev := range events {
		b, _ := json.Marshal(ev)
		fmt.Fprintf(&stream, "event: %s\ndata: %s\n\n", ev.Type, b)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sandboxes/sb1/exec" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Accept") != "text/event-stream" || r.Header.Get("Authorization") != "Bearer "+testKey {
			http.Error(w, "bad headers", 400)
			return
		}
		var req proto.ExecRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Shell != "run" || req.Stdin != "input" {
			http.Error(w, "bad request", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fl, _ := w.(http.Flusher)
		data := stream.Bytes()
		// Split the first events byte by byte, then in medium chunks, to
		// exercise reassembly across arbitrary read boundaries.
		pos := 0
		for pos < len(data) {
			n := 1
			if pos > 60 {
				n = 31
			}
			if pos+n > len(data) {
				n = len(data) - pos
			}
			w.Write(data[pos : pos+n])
			if fl != nil {
				fl.Flush()
			}
			pos += n
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, nil)
	var stdout, stderr strings.Builder
	var gotTypes []string
	exit, err := c.ExecStream(context.Background(), "sb1", proto.ExecRequest{Shell: "run", Stdin: "input"}, func(ev proto.ExecEvent) {
		gotTypes = append(gotTypes, ev.Type)
		switch ev.Type {
		case "stdout":
			stdout.WriteString(ev.Data)
		case "stderr":
			stderr.WriteString(ev.Data)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if exit != 7 {
		t.Fatalf("exit code: want 7 got %d", exit)
	}
	wantOut := "hello " + long + "salut ✓\n"
	if stdout.String() != wantOut {
		t.Fatalf("stdout mismatch: got %d bytes want %d", stdout.Len(), len(wantOut))
	}
	if stderr.String() != "warn\n" {
		t.Fatalf("stderr: %q", stderr.String())
	}
	if strings.Join(gotTypes, ",") != "stdout,stderr,stdout,stdout,exit" {
		t.Fatalf("types: %v", gotTypes)
	}
}

func TestReadSSEParsing(t *testing.T) {
	// CRLF, comments, multi-line data joined with newline, split reads.
	input := ": keepalive\r\n" +
		"event: stdout\r\n" +
		"data: {\"type\":\"stdout\",\r\n" +
		"data: \"data\":\"x\"}\r\n\r\n" +
		"data: {\"type\":\"exit\"}\n\n"
	var got []proto.ExecEvent
	r := &chunkReader{data: []byte(input), size: 1}
	if err := ReadSSE(r, func(ev proto.ExecEvent) { got = append(got, ev) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Type != "stdout" || got[0].Data != "x" || got[1].Type != "exit" || got[1].ExitCode != 0 {
		t.Fatalf("events: %+v", got)
	}

	// Invalid JSON is a parse error.
	err := ReadSSE(strings.NewReader("data: not-json\n\n"), nil)
	if err == nil || !strings.Contains(err.Error(), "sse:") {
		t.Fatalf("want sse parse error, got %v", err)
	}
}

type chunkReader struct {
	data []byte
	size int
	pos  int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := r.size
	if n > len(p) {
		n = len(p)
	}
	if r.pos+n > len(r.data) {
		n = len(r.data) - r.pos
	}
	copy(p[:n], r.data[r.pos:r.pos+n])
	r.pos += n
	return n, nil
}

func TestExecStreamErrors(t *testing.T) {
	t.Run("missing exit event", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: stdout\ndata: {\"type\":\"stdout\",\"data\":\"hi\"}\n\n")
		}))
		defer srv.Close()
		c := newTestClient(t, srv.URL, nil)
		exit, err := c.ExecStream(context.Background(), "sb1", proto.ExecRequest{Shell: "x"}, nil)
		if err == nil || exit != -1 || !strings.Contains(err.Error(), "without an exit event") {
			t.Fatalf("want missing exit error, got exit=%d err=%v", exit, err)
		}
	})
	t.Run("http error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":"invalid API key"}`)
		}))
		defer srv.Close()
		c := newTestClient(t, srv.URL, nil)
		_, err := c.ExecStream(context.Background(), "sb1", proto.ExecRequest{Shell: "x"}, nil)
		var ae *APIError
		if !errors.As(err, &ae) || ae.StatusCode != 401 {
			t.Fatalf("want typed 401, got %v", err)
		}
	})
	t.Run("exit zero omitted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: exit\ndata: {\"type\":\"exit\"}\n\n")
		}))
		defer srv.Close()
		c := newTestClient(t, srv.URL, nil)
		exit, err := c.ExecStream(context.Background(), "sb1", proto.ExecRequest{Shell: "x"}, nil)
		if err != nil || exit != 0 {
			t.Fatalf("want exit 0, got %d %v", exit, err)
		}
	})
}

func TestExecJSONAndLimits(t *testing.T) {
	var gotReq proto.ExecRequest
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Store(true)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/sandboxes/sb1/exec" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Accept") == "text/event-stream" {
			t.Error("JSON exec must not ask for SSE")
		}
		json.NewDecoder(r.Body).Decode(&gotReq)
		fmt.Fprint(w, `{"exit_code":3,"stdout":"ok","stderr":"bad","duration_ms":12}`)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, nil)
	res, err := c.Exec(context.Background(), "sb1", proto.ExecRequest{Cmd: []string{"echo", "ok"}, Env: map[string]string{"A": "1"}})
	if err != nil || res.ExitCode != 3 || res.Stdout != "ok" || res.Stderr != "bad" {
		t.Fatalf("exec: %+v %v", res, err)
	}
	if len(gotReq.Cmd) != 2 || gotReq.Env["A"] != "1" {
		t.Fatalf("server got %+v", gotReq)
	}

	// Oversized exec request is refused locally.
	hit.Store(false)
	_, err = c.ExecStream(context.Background(), "sb1", proto.ExecRequest{Shell: "cat", Stdin: strings.Repeat("a", MaxExecRequestBytes)}, nil)
	var tl *TooLargeError
	if !errors.As(err, &tl) || tl.What != "exec request" || tl.Limit != MaxExecRequestBytes {
		t.Fatalf("want TooLargeError, got %v", err)
	}
	if hit.Load() {
		t.Fatal("oversized request reached the server")
	}
}

func TestFilesAndPreview(t *testing.T) {
	var mu sync.Mutex
	files := map[string][]byte{}
	modes := map[string]string{}
	var lastAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastAuth = r.Header.Get("Authorization")
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":"invalid API key"}`)
			return
		}
		switch {
		case r.URL.Path == "/v1/sandboxes/sb1/files" && r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			p := r.URL.Query().Get("path")
			mu.Lock()
			files[p] = b
			modes[p] = r.URL.Query().Get("mode")
			mu.Unlock()
			fmt.Fprintf(w, `{"path":%q,"size":%d}`, p, len(b))
		case r.URL.Path == "/v1/sandboxes/sb1/files" && r.Method == http.MethodGet:
			p := r.URL.Query().Get("path")
			if p == "/dir" {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":"is a directory; use /v1/files/list"}`)
				return
			}
			mu.Lock()
			b, ok := files[p]
			mu.Unlock()
			if !ok {
				w.WriteHeader(404)
				fmt.Fprint(w, `{"error":"no such file"}`)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(b)
		case r.URL.Path == "/v1/sandboxes/sb1/files" && r.Method == http.MethodDelete:
			mu.Lock()
			delete(files, r.URL.Query().Get("path"))
			mu.Unlock()
			w.WriteHeader(204)
		case r.URL.Path == "/v1/sandboxes/sb1/files/list" && r.Method == http.MethodGet:
			fmt.Fprintf(w, `[{"name":"a.bin","path":"/a.bin","size":4,"mode":"-rwxr-xr-x","is_dir":false,"mod_time":"2026-12-21T10:00:00Z"}]`)
		case r.URL.Path == "/v1/sandboxes/sb1/preview/3000" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"url":"https://3000-sb1.safepit.localhost/"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, nil)
	ctx := context.Background()
	bin := []byte{0, 1, 2, 255}
	if err := c.WriteFile(ctx, "sb1", "/a.bin", bin, 0o755); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if !bytes.Equal(files["/a.bin"], bin) || modes["/a.bin"] != "755" {
		t.Fatalf("upload: %v mode=%q", files["/a.bin"], modes["/a.bin"])
	}
	mu.Unlock()
	got, err := c.ReadFile(ctx, "sb1", "/a.bin")
	if err != nil || !bytes.Equal(got, bin) {
		t.Fatalf("read: %v %v", got, err)
	}
	entries, err := c.ListFiles(ctx, "sb1", "/")
	if err != nil || len(entries) != 1 || entries[0].Name != "a.bin" || entries[0].Mode != "-rwxr-xr-x" || entries[0].IsDir {
		t.Fatalf("list: %+v %v", entries, err)
	}
	if err := c.DeleteFile(ctx, "sb1", "/a.bin"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	_, still := files["/a.bin"]
	mu.Unlock()
	if still {
		t.Fatal("delete did not remove file")
	}
	// Directory read error is a typed 400.
	_, err = c.ReadFile(ctx, "sb1", "/dir")
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 400 || !strings.Contains(ae.Message, "is a directory") {
		t.Fatalf("dir read: %v", err)
	}
	pu, err := c.PreviewURL(ctx, "sb1", 3000)
	if err != nil || pu != "https://3000-sb1.safepit.localhost/" {
		t.Fatalf("preview: %q %v", pu, err)
	}
	if _, err := c.PreviewURL(ctx, "sb1", 0); err == nil {
		t.Fatal("bad port accepted")
	}
	mu.Lock()
	if lastAuth != "Bearer "+testKey {
		t.Fatalf("auth header: %q", lastAuth)
	}
	mu.Unlock()

	// Oversized file is refused locally.
	big := make([]byte, MaxFileSize+1)
	err = c.WriteFile(ctx, "sb1", "/big", big, 0)
	var tl *TooLargeError
	if !errors.As(err, &tl) || tl.What != "file" || tl.Limit != MaxFileSize {
		t.Fatalf("want TooLargeError, got %v", err)
	}
}

func TestNormalizeURL(t *testing.T) {
	cases := []struct {
		in, want string
		bad      bool
	}{
		{"", "http://localhost:8080", false},
		{"localhost:9000/", "http://localhost:9000", false},
		{"HTTP://Example.COM:8080///", "http://example.com:8080", false},
		{"https://safepit.example.com/api/", "https://safepit.example.com/api", false},
		{"ftp://example.com", "", true},
		{"http://user:pass@example.com", "", true},
		{"http://example.com?x=1", "", true},
		{"http://", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeURL(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("NormalizeURL(%q): want error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("NormalizeURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

// The exit event ends the command: what comes after it, or a connection that
// stays open, must not hide the exit code or hang the caller.
func TestExecStreamStopsAtExit(t *testing.T) {
	for name, tail := range map[string]func(w http.ResponseWriter, r *http.Request){
		"connection stays open": func(w http.ResponseWriter, r *http.Request) {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
		"connection breaks": func(w http.ResponseWriter, r *http.Request) {
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, "data: {\"type\":\"exit\",\"exit_code\":3}\n\n")
				tail(w, r)
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			exit, err := newTestClient(t, srv.URL, nil).ExecStream(ctx, "sb1", proto.ExecRequest{Shell: "x"}, nil)
			if err != nil || exit != 3 {
				t.Fatalf("exit=%d err=%v, want 3 and no error", exit, err)
			}
		})
	}
}

// A connection cut in the middle of an event leaves a partial event behind,
// which must be dropped, not parsed.
func TestExecStreamCutInsideAnEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"type\":\"stdout\",\"data\":\"hi\"}\n\ndata: {\"type\":\"exit\",\"exit_")
	}))
	defer srv.Close()
	exit, err := newTestClient(t, srv.URL, nil).ExecStream(context.Background(), "sb1", proto.ExecRequest{Shell: "x"}, nil)
	if exit != -1 || err == nil || !strings.Contains(err.Error(), "without an exit event") {
		t.Fatalf("exit=%d err=%v", exit, err)
	}
}

func TestParseRetryAfterHugeValue(t *testing.T) {
	d, ok := parseRetryAfter("10000000000", time.Now())
	if !ok || d < DefaultMaxRetryWait {
		t.Fatalf("got %v %v, want a long wait", d, ok)
	}
}

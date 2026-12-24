package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// endless is a body that never ends.
type endless struct{ read int }

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	e.read += len(p)
	return len(p), nil
}

// An answer that is not the one asked for (a proxy's page, a cut body) must not
// read as a command that succeeded or a sandbox that exists.
func TestIncompleteAnswersAreErrors(t *testing.T) {
	ctx := context.Background()
	answer := func(body io.Reader) *Client {
		return fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
			return fakeResponse(r, 200, nil, body), nil
		})
	}
	for _, body := range []string{"", "\n\n", "\n{\"exit_code\":0,", "{}", "null", `{"stdout":"x"}`, `{"exit_code":null}`, `{"exit_code":0`, `{"exit_code":0} {}`, `{"exit_code":0}<html>`, "[]"} {
		if res, err := answer(strings.NewReader(body)).Exec(ctx, "sb1", proto.ExecRequest{Shell: "x"}); err == nil {
			t.Errorf("exec answer %q read as %+v", body, res)
		}
	}
	for _, body := range []string{"", "{}", "null", `{"status":"running"}`, `{"id":""}`, `{"id":"sb1"} x`} {
		if sb, err := answer(strings.NewReader(body)).CreateSandbox(ctx, proto.CreateSandboxRequest{}); err == nil {
			t.Errorf("create answer %q read as %+v", body, sb)
		}
		if sb, err := answer(strings.NewReader(body)).GetSandbox(ctx, "sb1"); err == nil {
			t.Errorf("get answer %q read as %+v", body, sb)
		}
	}
	if res, err := answer(strings.NewReader(" {\"exit_code\":3}\n")).Exec(ctx, "sb1", proto.ExecRequest{Shell: "x"}); err != nil || res.ExitCode != 3 {
		t.Errorf("exec: %+v, %v", res, err)
	}
}

// The answer of a long exec starts with blank lines, long before its result.
func TestLongExecAnswer(t *testing.T) {
	const object = `{"exit_code":3,"stdout":"ok","stderr":"","duration_ms":65000}`
	for name, tc := range map[string]struct {
		body string
		end  func(r *http.Request)
		want string // the error
	}{
		"whole":      {body: "\n\n\n" + object + "\n"},
		"cut":        {body: "\n\n", end: func(*http.Request) { panic(http.ErrAbortHandler) }, want: "unexpected EOF"},
		"cut inside": {body: "\n" + object[:20], end: func(*http.Request) { panic(http.ErrAbortHandler) }, want: "unexpected EOF"},
		"no result":  {body: "\n\n", want: "not the expected JSON"},
		"too long":   {body: "\n\n", end: func(r *http.Request) { <-r.Context().Done() }, want: "deadline exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				io.Copy(io.Discard, r.Body)
				io.WriteString(w, tc.body)
				http.NewResponseController(w).Flush()
				if tc.end != nil {
					tc.end(r)
				}
			}))
			defer srv.Close()
			ctx, cancel := context.WithCancel(t.Context())
			if name == "too long" {
				ctx, cancel = context.WithTimeout(t.Context(), 200*time.Millisecond)
			}
			defer cancel()
			res, err := newTestClient(t, srv.URL, nil).Exec(ctx, "sb1", proto.ExecRequest{Shell: "x"})
			if tc.want == "" {
				if err != nil || res.ExitCode != 3 || res.Stdout != "ok" {
					t.Errorf("exec: %+v, %v", res, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("exec: %+v, %v; want an error with %q", res, err, tc.want)
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("%d requests", n)
			}
		})
	}
}

func TestAnswerSizeIsBounded(t *testing.T) {
	body := &endless{}
	c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
		return fakeResponse(r, 200, nil, io.LimitReader(body, 2*maxAnswerBytes)), nil
	})
	if _, err := c.ListSandboxes(context.Background()); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("err = %v", err)
	}
	if body.read > maxAnswerBytes+1<<20 {
		t.Errorf("read %d bytes", body.read)
	}
}

// Redacting one key makes the text shorter: what follows it must not bring the
// first half of another key into what is kept.
func TestErrorCutBetweenKeysShowsNoPiece(t *testing.T) {
	for before := range len(testKey) + 1 {
		for _, body := range []string{
			strings.Repeat("x", maxErrorBody-before) + testKey + testKey,
			testKey + strings.Repeat("x", maxErrorBody-before) + testKey + "tail",
		} {
			c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
				return fakeResponse(r, 500, nil, strings.NewReader(body)), nil
			})
			_, err := c.GetSandbox(context.Background(), "sb1")
			if err == nil {
				t.Fatal("no error")
			}
			if strings.Contains(err.Error(), testKey[:4]) {
				t.Fatalf("%d bytes before the cut: the error has a piece of the key: …%q", before, err.Error()[maxErrorBody-60:])
			}
		}
	}
}

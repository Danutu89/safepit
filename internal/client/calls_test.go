package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// answerWith is a client whose gateway gives every request the same answer. It
// keeps the last request, with its body.
func answerWith(t *testing.T, status int, h http.Header, body string) (c *Client, last func() (method, path, sent string)) {
	t.Helper()
	var method, path, sent string
	c = fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
		method, path, sent = r.Method, r.URL.RequestURI(), ""
		if r.Body != nil {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			sent = string(b)
		}
		return fakeResponse(r, status, h, strings.NewReader(body)), nil
	})
	return c, func() (string, string, string) { return method, path, sent }
}

func TestLeaseAndAccessCalls(t *testing.T) {
	c, last := answerWith(t, 200, nil, `{"id":"x"}`)
	for want, call := range map[string]func() error{
		`PUT /v1/sandboxes/sb/leases/a%2Fb {"ttl_sec":60}`: func() error { _, err := c.PutLease(t.Context(), "sb", "a/b", 60); return err },
		`DELETE /v1/sandboxes/sb/leases/a `:                func() error { return c.DeleteLease(t.Context(), "sb", "a") },
		`POST /v1/sandboxes/sb/access-requests {"hosts":["a.example"],"reason":"docs"}`: func() error {
			ar, err := c.RequestAccess(t.Context(), "sb", proto.CreateAccessRequest{Hosts: []string{"a.example"}, Reason: "docs"})
			if ar.ID != "x" {
				t.Errorf("request %+v", ar)
			}
			return err
		},
	} {
		if err := call(); err != nil {
			t.Errorf("%s: %v", want, err)
		}
		if m, p, b := last(); m+" "+p+" "+b != want {
			t.Errorf("sent %s %s %s, want %s", m, p, b, want)
		}
	}
}

// Lists are never null for the caller, who may print them as JSON.
func TestEmptyListsAreNotNull(t *testing.T) {
	c, _ := answerWith(t, 200, nil, "null")
	if l, err := c.ListAuthProfiles(t.Context()); l == nil || err != nil {
		t.Errorf("logins: %v, %v", l, err)
	}
	if l, err := c.ListSecrets(t.Context()); l == nil || err != nil {
		t.Errorf("secrets: %v, %v", l, err)
	}
}

// An answer without what was asked for is no success.
func TestAnswersWithoutTheirResult(t *testing.T) {
	c, _ := answerWith(t, 200, nil, "{}")
	for name, call := range map[string]func() error{
		"snapshot": func() error { _, err := c.GetSnapshot(t.Context(), "a"); return err },
		"token":    func() error { _, err := c.CreateMCPToken(t.Context(), "sb"); return err },
		"stream": func() error {
			_, err := c.DesktopStream(t.Context(), "sb", proto.DesktopStreamRequest{})
			return err
		},
		"mcp":  func() error { return c.CheckMCP(t.Context(), "") },
		"fork": func() error { _, err := c.ForkSandbox(t.Context(), "sb", proto.ForkRequest{}); return err },
		"log":  func() error { _, _, _, err := c.ProcessLog(t.Context(), "sb", 4, 0); return err },
	} {
		if err := call(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// An older gateway makes one fork whatever the count: the caller hears of it and
// gets the one there is, to delete it.
func TestForkByAnOlderGateway(t *testing.T) {
	c, last := answerWith(t, 200, nil, `{"id":"sb2","state":"running"}`)
	l, err := c.ForkSandbox(t.Context(), "sb", proto.ForkRequest{Count: 3})
	if err == nil || !strings.Contains(err.Error(), "made 1 forks and not 3") || len(l) != 1 || l[0].ID != "sb2" {
		t.Errorf("%+v, %v", l, err)
	}
	if _, err := c.ForkSandbox(t.Context(), "sb", proto.ForkRequest{Count: 1}); err != nil {
		t.Error(err)
	}
	if _, _, sent := last(); strings.Contains(sent, "count") {
		t.Errorf("a gateway from before counts got %s", sent)
	}
}

func TestInvalidTextIsNotSent(t *testing.T) {
	c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
		t.Errorf("sent %s", r.URL)
		return nil, errors.New("no")
	})
	bad := map[string]string{"a": "\xff"}
	for name, call := range map[string]func() error{
		"fork":  func() error { _, err := c.ForkSandbox(t.Context(), "sb", proto.ForkRequest{Metadata: bad}); return err },
		"list":  func() error { _, err := c.ListSandboxesWith(t.Context(), bad); return err },
		"token": func() error { return c.SetAgentToken(t.Context(), "claude", "\xff") },
		"exec":  func() error { _, err := c.Exec(t.Context(), "sb", proto.ExecRequest{Shell: "\xff"}); return err },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFailedReadsAreErrors(t *testing.T) {
	refused, _ := answerWith(t, 404, nil, `{"error":"sandbox not found"}`)
	log := http.Header{proto.HeaderLogOffset: {"0"}, proto.HeaderLogEnd: {"10"}}
	cut := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
		return fakeResponse(r, 200, log, io.MultiReader(strings.NewReader("part"), brokenReader{})), nil
	})
	calls := map[string]func(c *Client) (int, error){
		"screenshot": func(c *Client) (int, error) { b, err := c.DesktopScreenshot(t.Context(), "sb"); return len(b), err },
		"log": func(c *Client) (int, error) {
			b, next, more, err := c.ProcessLog(t.Context(), "sb", 4, 7)
			if next != 7 || more {
				t.Errorf("go on at %d, more %v: the part from 7 was not read", next, more)
			}
			return len(b), err
		},
		"file": func(c *Client) (int, error) { b, err := c.ReadFile(t.Context(), "sb", "f"); return len(b), err },
	}
	for name, call := range calls {
		var ae *APIError
		if n, err := call(refused); n != 0 || !errors.As(err, &ae) || ae.StatusCode != 404 {
			t.Errorf("%s of no sandbox: %d bytes, %v", name, n, err)
		}
		if n, err := call(cut); n != 0 || err == nil || strings.Contains(err.Error(), testKey) {
			t.Errorf("%s cut short: %d bytes, %v", name, n, err)
		}
	}
	var ae *APIError
	if _, _, err := refused.ListSandboxPage(t.Context(), 10, "c"); !errors.As(err, &ae) {
		t.Errorf("page: %v", err)
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("cut") }

// Without retries a 429 is the caller's at once, with how long to wait.
func TestNoRetries(t *testing.T) {
	calls := 0
	c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
		calls++
		return fakeResponse(r, 429, http.Header{"Retry-After": {"1"}}, strings.NewReader("{}")), nil
	})
	c.maxRetries = -1
	var ae *APIError
	if _, err := c.ListSandboxes(t.Context()); !errors.As(err, &ae) || ae.RetryAfter != time.Second || calls != 1 {
		t.Errorf("%d calls, %v", calls, err)
	}
}

// A caller's own redirect rule still holds, after the client's.
func TestRedirectRuleOfTheCaller(t *testing.T) {
	c := newTestClient(t, "http://gw.test", func(cfg *Config) {
		cfg.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return fakeResponse(r, 302, http.Header{"Location": {"/elsewhere"}}, strings.NewReader("")), nil
			}),
			CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("not for me") },
		}
	})
	if _, err := c.ListSandboxes(context.Background()); err == nil || !strings.Contains(err.Error(), "not for me") {
		t.Errorf("err = %v", err)
	}
}

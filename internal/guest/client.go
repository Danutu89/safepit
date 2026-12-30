package guest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/proto"
)

// Client speaks the guest-agent API. The same client works against the
// guest directly (over a Unix socket / vsock dialer), through a node
// (/internal/v1/sandboxes/{id}/guest) or through the public API
// (/v1/sandboxes/{id}) since those paths mirror the guest's.
type Client struct {
	// Base is the URL prefix, e.g. "http://guest" or
	// "http://node:7070/internal/v1/sandboxes/sb123/guest".
	Base string
	HTTP *http.Client
	// Header is added to every request (auth).
	Header http.Header
	// Public drops the guest's "/v1" prefix, for a Base like
	// "https://gw/v1/sandboxes/sb123" (the public routes mirror the guest's).
	Public bool
	// MaxResponse bounds the size of an answer (0 = no limit). The node sets
	// it: the other end is the sandbox.
	MaxResponse int64

	answered func(http.Header) // gets those of a good answer
}

func (c *Client) url(path string, q url.Values) string {
	if c.Public {
		path = strings.TrimPrefix(path, "/v1")
	}
	u := strings.TrimRight(c.Base, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.url(path, q), body)
	if err != nil {
		return err
	}
	for k, vs := range c.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return decodeErr(resp)
	}
	if c.answered != nil {
		c.answered(resp.Header)
	}
	if c.MaxResponse > 0 {
		resp.Body = http.MaxBytesReader(nil, resp.Body, c.MaxResponse)
	}
	switch v := out.(type) {
	case nil:
		io.Copy(io.Discard, resp.Body)
		return nil
	case *[]byte:
		b, err := io.ReadAll(resp.Body)
		*v = b
		return cutAnswer(err)
	default:
		return cutAnswer(json.NewDecoder(resp.Body).Decode(out))
	}
}

// CutAnswerError is an answer that started, with a 2xx, and ended before it was
// whole: whatever was asked for may have been done, in part or in full.
type CutAnswerError struct{ Err error }

func (e *CutAnswerError) Error() string { return "the answer was cut: " + e.Err.Error() }
func (e *CutAnswerError) Unwrap() error { return e.Err }

// cutAnswer tells an answer that was cut from one that isn't what was asked for.
func cutAnswer(err error) error {
	var syntax *json.SyntaxError
	var kind *json.UnmarshalTypeError
	if err == nil || errors.As(err, &syntax) || errors.As(err, &kind) {
		return err
	}
	return &CutAnswerError{err}
}

// StatusError is a non-2xx answer.
type StatusError struct {
	Code    int
	Message string
	Kind    string // proto.Code*, if the answer has one
}

func (e *StatusError) Error() string { return fmt.Sprintf("http %d: %s", e.Code, e.Message) }

func decodeErr(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if d, ok := proto.ParseError(b); ok {
		return &StatusError{Code: resp.StatusCode, Message: d.Message, Kind: d.Code}
	}
	return &StatusError{Code: resp.StatusCode, Message: strings.TrimSpace(string(b))}
}

// Status returns the guest's activity counters.
func (c *Client) Status(ctx context.Context) (proto.GuestStatus, error) {
	var st proto.GuestStatus
	err := c.do(ctx, http.MethodGet, "/v1/status", nil, nil, &st)
	return st, err
}

// Exec runs a command and waits for it (or starts it, if Background).
func (c *Client) Exec(ctx context.Context, req proto.ExecRequest) (proto.ExecResult, error) {
	var res proto.ExecResult
	b, _ := json.Marshal(req)
	err := c.do(ctx, http.MethodPost, "/v1/exec", nil, bytes.NewReader(b), &res)
	return res, err
}

// ErrNoTimeLimit is a guest agent too old for the limit of Start.
var ErrNoTimeLimit = errors.New("the guest agent is too old to end a background process after a time")

// Start starts a background process, which the guest ends after limit unless
// that is 0. The error of a command that can't be started is in the result.
func (c *Client) Start(ctx context.Context, req proto.ExecRequest, limit time.Duration) (proto.ExecResult, error) {
	req.Background = true
	if limit <= 0 {
		return c.Exec(ctx, req)
	}
	var kept http.Header
	cc := *c
	cc.Header = c.Header.Clone()
	if cc.Header == nil {
		cc.Header = http.Header{}
	}
	cc.Header.Set(proto.HeaderStopAfter, strconv.FormatInt(max(limit.Milliseconds(), 1), 10))
	cc.answered = func(h http.Header) { kept = h }
	res, err := cc.Exec(ctx, req)
	if err == nil && res.PID != 0 && kept.Get(proto.HeaderStopAfter) == "" {
		_ = c.Kill(ctx, res.PID)
		return proto.ExecResult{}, ErrNoTimeLimit
	}
	return res, err
}

// ExecStream runs a command and calls fn for every SSE event. It returns
// the exit code from the final "exit" event.
func (c *Client) ExecStream(ctx context.Context, req proto.ExecRequest, fn func(proto.ExecEvent)) (int, error) {
	b, _ := json.Marshal(req)
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url("/v1/exec", nil), bytes.NewReader(b))
	if err != nil {
		return -1, err
	}
	for k, vs := range c.Header {
		for _, v := range vs {
			hreq.Header.Add(k, v)
		}
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(hreq)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return -1, decodeErr(resp)
	}
	exit, seenExit := -1, false
	err = readSSE(resp.Body, func(ev proto.ExecEvent) bool {
		if ev.Type == "exit" {
			exit, seenExit = ev.ExitCode, true
		}
		if fn != nil {
			fn(ev)
		}
		// The exit event is the last one: do not wait for the connection.
		return !seenExit
	})
	if err == nil && !seenExit {
		err = errors.New("exec stream ended without an exit event")
	}
	return exit, err
}

// ReadSSE parses a stream of exec events. An event the stream ends in the
// middle of is dropped.
func ReadSSE(r io.Reader, fn func(proto.ExecEvent)) error {
	return readSSE(r, func(ev proto.ExecEvent) bool {
		fn(ev)
		return true
	})
}

// readSSE is ReadSSE that stops when fn returns false.
func readSSE(r io.Reader, fn func(proto.ExecEvent) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[:i], nil
		}
		if atEOF {
			return len(data), nil, nil // a line without an end was cut
		}
		return 0, nil, nil
	})
	for sc.Scan() {
		data, ok := bytes.CutPrefix(bytes.TrimRight(sc.Bytes(), "\r"), []byte("data: "))
		if !ok {
			continue
		}
		var ev proto.ExecEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			return fmt.Errorf("sse: %w", err)
		}
		if !fn(ev) {
			return nil
		}
	}
	return sc.Err()
}

// ReadFile returns a file's bytes.
func (c *Client) ReadFile(ctx context.Context, path string) ([]byte, error) {
	var b []byte
	err := c.do(ctx, http.MethodGet, "/v1/files", url.Values{"path": {path}}, nil, &b)
	return b, err
}

// WriteFile creates or replaces a file (parents are created).
func (c *Client) WriteFile(ctx context.Context, path string, data []byte) error {
	req := url.Values{"path": {path}}
	return c.doRaw(ctx, http.MethodPut, "/v1/files", req, data)
}

func (c *Client) doRaw(ctx context.Context, method, path string, q url.Values, data []byte) error {
	h := c.Header.Clone()
	if h == nil {
		h = http.Header{}
	}
	h.Set("Content-Type", "application/octet-stream")
	cc := *c
	cc.Header = h
	return cc.do(ctx, method, path, q, bytes.NewReader(data), nil)
}

// ListFiles lists a directory.
func (c *Client) ListFiles(ctx context.Context, path string) ([]proto.FileEntry, error) {
	var out []proto.FileEntry
	err := c.do(ctx, http.MethodGet, "/v1/files/list", url.Values{"path": {path}}, nil, &out)
	return out, err
}

// DeleteFile removes a file or directory tree.
func (c *Client) DeleteFile(ctx context.Context, path string) error {
	return c.do(ctx, http.MethodDelete, "/v1/files", url.Values{"path": {path}}, nil, nil)
}

// Import unpacks a tar over the sandbox's files (POST /v1/import).
func (c *Client) Import(ctx context.Context, tar io.Reader) error {
	return c.do(ctx, http.MethodPost, "/v1/import", nil, tar, nil)
}

// SetEnv merges env vars into the agent's exec environment (PUT /v1/env).
func (c *Client) SetEnv(ctx context.Context, env map[string]string) error {
	b, _ := json.Marshal(struct {
		Env map[string]string `json:"env"`
	}{Env: env})
	return c.do(ctx, http.MethodPut, "/v1/env", nil, bytes.NewReader(b), nil)
}

// PutPlaceholders writes files into the home directories (PUT /v1/placeholders).
func (c *Client) PutPlaceholders(ctx context.Context, files []proto.PlaceholderFile) error {
	b, err := json.Marshal(proto.PlaceholdersRequest{Files: files})
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPut, "/v1/placeholders", nil, bytes.NewReader(b), nil)
}

// PutAuth puts the session of an agent in the guest's memory, in place of the
// one it has.
func (c *Client) PutAuth(ctx context.Context, b proto.AuthBundle) error {
	parts, err := authbundle.Encode(b)
	if err != nil {
		return err
	}
	return c.doRaw(ctx, http.MethodPut, "/v1/auth-bundle", nil, bytes.Join(parts, nil))
}

// GetAuth reads the session of an agent as it is now.
func (c *Client) GetAuth(ctx context.Context, agent string) (proto.AuthBundle, error) {
	var data []byte
	if err := c.do(ctx, http.MethodGet, "/v1/auth-bundle", url.Values{"agent": {agent}}, nil, &data); err != nil {
		return proto.AuthBundle{}, err
	}
	return authbundle.Decode(data)
}

// DeleteAuth wipes the session of an agent from the guest.
func (c *Client) DeleteAuth(ctx context.Context, agent string) error {
	return c.do(ctx, http.MethodDelete, "/v1/auth-bundle", url.Values{"agent": {agent}}, nil, nil)
}

// SetCA installs the sandbox's egress CA (PUT /v1/ca): /etc/safepit/ca.pem and,
// in a VM or a container, the system trust store. A guest restored from a
// snapshot may run an older agent without that endpoint; it gets the file.
func (c *Client) SetCA(ctx context.Context, pemBytes []byte) error {
	err := c.doRaw(ctx, http.MethodPut, "/v1/ca", nil, pemBytes)
	var se *StatusError
	if errors.As(err, &se) && (se.Code == http.StatusNotFound || se.Code == http.StatusMethodNotAllowed) {
		return c.WriteFile(ctx, caCertPath, pemBytes)
	}
	return err
}

// Trim has the guest tell its disk which blocks are free.
func (c *Client) Trim(ctx context.Context, req proto.TrimRequest) (proto.TrimResponse, error) {
	var res proto.TrimResponse
	b, _ := json.Marshal(req)
	err := c.do(ctx, http.MethodPost, "/v1/system/trim", nil, bytes.NewReader(b), &res)
	return res, err
}

// Sync pushes the current clock and fresh entropy to a guest after resume,
// restore or fork.
func (c *Client) Sync(ctx context.Context, req proto.SyncRequest) (*proto.SyncResponse, error) {
	var res proto.SyncResponse
	b, _ := json.Marshal(req)
	if err := c.do(ctx, http.MethodPost, "/v1/system/sync", nil, bytes.NewReader(b), &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// PrepareTemplate readies a VM started for a template snapshot. An agent that
// does not know such VMs answers 404.
func (c *Client) PrepareTemplate(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/v1/template/prepare", nil, nil, nil)
}

// Identify makes a VM restored from a template snapshot a sandbox of its own.
// Until then the agent refuses everything else, and it works once.
func (c *Client) Identify(ctx context.Context, req proto.IdentityRequest) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/v1/identity", nil, bytes.NewReader(b), nil)
}

// ReadLogs returns what start hooks and background processes printed. An agent
// that doesn't copy it answers 404.
func (c *Client) ReadLogs(ctx context.Context, req proto.GuestLogsRequest) (proto.GuestLogs, error) {
	var res proto.GuestLogs
	b, err := json.Marshal(req)
	if err != nil {
		return res, err
	}
	err = c.do(ctx, http.MethodPost, "/v1/logs/read", nil, bytes.NewReader(b), &res)
	return res, err
}

// Procs lists background processes.
func (c *Client) Procs(ctx context.Context) ([]proto.Process, error) {
	var out []proto.Process
	err := c.do(ctx, http.MethodGet, "/v1/procs", nil, nil, &out)
	return out, err
}

// Kill kills a background process group.
func (c *Client) Kill(ctx context.Context, pid int) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/v1/procs/%d/kill", pid), nil, nil, nil)
}

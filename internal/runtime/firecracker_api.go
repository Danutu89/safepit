package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const maxAPIAnswer = 1 << 20

// fcIdleConn is how long a connection to an API socket is kept with nothing to
// say: over one operation and the next, not for as long as a sandbox runs.
const fcIdleConn = 30 * time.Second

// fcClient is a tiny Firecracker HTTP-over-Unix-socket client (stdlib only). A
// sandbox has one for as long as it is here (fcInst.api), so the calls of an
// operation share a connection.
type fcClient struct {
	hc *http.Client
}

func newFCClient(apiSock string) *fcClient {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialGuestSocket(ctx, apiSock)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: fcIdleConn,
	}
	return &fcClient{hc: &http.Client{Transport: tr}}
}

// close ends the connections that nothing uses. The client still works after it.
func (c *fcClient) close() {
	if c == nil {
		return
	}
	if tr, ok := c.hc.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

func (c *fcClient) put(ctx context.Context, path string, in any) error {
	return c.do(ctx, http.MethodPut, path, in, nil)
}

func (c *fcClient) patch(ctx context.Context, path string, in any) error {
	return c.do(ctx, http.MethodPatch, path, in, nil)
}

// fcAPIError is an answer of Firecracker that refuses a call.
type fcAPIError struct {
	method, path string
	code         int
	msg          string
}

func (e *fcAPIError) Error() string {
	return fmt.Sprintf("runtime/firecracker: %s %s: http %d: %s", e.method, e.path, e.code, e.msg)
}

func (c *fcClient) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://firecracker"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("runtime/firecracker: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return &fcAPIError{method: method, path: path, code: resp.StatusCode, msg: strings.TrimSpace(string(b))}
	}
	// The guest may have taken over the VMM: read no more than an answer needs.
	answer := io.LimitReader(resp.Body, maxAPIAnswer)
	if out != nil {
		return json.NewDecoder(answer).Decode(out)
	}
	_, _ = io.Copy(io.Discard, answer)
	return nil
}

// Wait for the API socket to accept connections, bounded.
func waitAPIReady(ctx context.Context, apiSock string, timeout time.Duration) error {
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	poll := newPoll(fcPollInterval)
	for {
		c, err := dialGuestSocket(wctx, apiSock)
		if err == nil {
			c.Close()
			return nil
		}
		select {
		case <-wctx.Done():
			return fmt.Errorf("runtime/firecracker: API socket %s not ready: %w", apiSock, wctx.Err())
		case <-time.After(poll.next()):
		}
	}
}

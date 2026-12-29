package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/ws"
)

// tunnelKeepAlive is how often a tunnel pings the gateway; tests shorten it.
var tunnelKeepAlive = 30 * time.Second

// Tunnel is a TCP connection to a port on the loopback of a sandbox. One
// goroutine may Read while others Write. CloseWrite is a half-close: the
// sandbox's side reads EOF and may still answer.
//
// Once the sandbox's side has ended, the connection is still read, by a
// goroutine of its own, until it closes: the keepalive has to see the gateway
// while the client sends, and the error that may end the tunnel then is the
// tunnel's. Wait returns it.
type Tunnel struct {
	c *ws.Conn

	rmu  sync.Mutex
	buf  []byte
	rerr error

	wmu   sync.Mutex
	ended bool

	closed atomic.Bool // by Close: what fails after it is no error of the tunnel's
	once   sync.Once
	done   chan struct{} // closed once nothing more is read; err is then final
	err    error
}

// OpenTunnel connects to 127.0.0.1:port in the sandbox. The sandbox is woken
// if it was paused, and doesn't pause while the tunnel is open. Ending ctx
// ends it.
func (c *Client) OpenTunnel(ctx context.Context, id string, port int) (*Tunnel, error) {
	if id == "" || id == "." || id == ".." {
		return nil, fmt.Errorf("invalid sandbox id %q", id)
	}
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("invalid port %d: a number from 1 to 65535", port)
	}
	rt := c.hc.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	h := http.Header{}
	if c.userAgent != "" {
		h.Set("User-Agent", c.userAgent)
	}
	if c.apiKey != "" {
		h.Set("Authorization", "Bearer "+c.apiKey)
	}
	conn, err := ws.Dial(ctx, rt, c.endpoint("/v1/sandboxes/"+url.PathEscape(id)+"/tunnel/"+strconv.Itoa(port), nil), h, 2*ptywire.MaxData)
	var se *ws.StatusError
	if errors.As(err, &se) {
		if to, err := se.Response.Location(); err == nil && se.Response.StatusCode/100 == 3 {
			se.Response.Body.Close()
			return nil, fmt.Errorf("the gateway redirects to %s://%s; use that address as the gateway URL", to.Scheme, to.Host)
		}
		retry, _ := parseRetryAfter(se.Response.Header.Get("Retry-After"), time.Now())
		return nil, decodeAPIError(se.Response, retry, c.apiKey)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("open tunnel: %w", c.hideKey(err))
	}
	go conn.KeepAlive(tunnelKeepAlive)
	return &Tunnel{c: conn, done: make(chan struct{})}, nil
}

// Read returns what the sandbox's side sent, then io.EOF once it closed its
// side.
func (t *Tunnel) Read(p []byte) (int, error) {
	t.rmu.Lock()
	defer t.rmu.Unlock()
	for len(t.buf) == 0 {
		if t.rerr != nil {
			return 0, t.rerr
		}
		t.next()
	}
	n := copy(p, t.buf)
	t.buf = t.buf[n:]
	return n, nil
}

// next reads one message; with rmu held.
func (t *Tunnel) next() {
	b, _, err := t.c.Read()
	var ce *ws.CloseError
	switch {
	case errors.As(err, &ce) && ce.Reason != "":
		t.rerr = errors.New(ce.Reason)
	case err != nil:
		// Before the sandbox's end even a goodbye is a loss.
		t.rerr = fmt.Errorf("the connection to the tunnel was lost: %w", err)
	}
	if err != nil {
		if t.closed.Load() {
			t.finish(nil)
		} else {
			t.finish(t.rerr)
		}
		return
	}
	f, err := ptywire.Parse(b)
	if err != nil {
		t.rerr = err
		t.finish(err)
		return
	}
	switch f.Type {
	case ptywire.TCPData:
		t.buf = f.Data
	case ptywire.TCPEnd:
		t.rerr = io.EOF
		go t.drain()
	case ptywire.TCPError:
		t.rerr = errors.New(strings.TrimSpace(string(f.Data)))
		t.finish(t.rerr)
	default:
		t.rerr = errors.New("tunnel: not a frame of the sandbox's side")
		t.finish(t.rerr)
	}
}

// readErr is what a failed read of the connection means after the sandbox's
// end: the reason the other side gave, nil for a goodbye without one or after
// Close, else a lost connection.
func (t *Tunnel) readErr(err error) error {
	var ce *ws.CloseError
	switch {
	case errors.As(err, &ce) && ce.Reason != "":
		return errors.New(ce.Reason)
	case errors.As(err, &ce):
		return nil
	case t.closed.Load():
		return nil
	}
	return fmt.Errorf("the connection to the tunnel was lost: %w", err)
}

// drain reads the connection after the sandbox's TCPEnd, until it closes. Read
// answers the gateway's pings; nothing but an error may come.
func (t *Tunnel) drain() {
	b, _, err := t.c.Read()
	if err != nil {
		t.finish(t.readErr(err))
		return
	}
	if f, err := ptywire.Parse(b); err == nil && f.Type == ptywire.TCPError {
		t.finish(errors.New(strings.TrimSpace(string(f.Data))))
	} else {
		t.finish(errors.New("tunnel: the sandbox's side sent after its end"))
	}
	t.c.Close(ws.CloseProtocol, "")
}

// finish says that the tunnel has ended, with err (nil: a normal end).
func (t *Tunnel) finish(err error) {
	t.once.Do(func() {
		t.err = err
		close(t.done)
	})
}

// Wait returns once the tunnel has ended: the error that ended it, or nil
// for a normal end or Close. The connection is read until then by Read, and
// after Read's io.EOF on its own.
func (t *Tunnel) Wait() error {
	<-t.done
	return t.err
}

// Done is closed once the tunnel has ended; Wait then returns at once.
func (t *Tunnel) Done() <-chan struct{} { return t.done }

// failed is the error of a failed write: the tunnel's, if it has ended with
// one, else err.
func (t *Tunnel) failed(err error) error {
	select {
	case <-t.done:
		if t.err != nil {
			return t.err
		}
	default:
	}
	return err
}

// Write sends p to the sandbox's side.
func (t *Tunnel) Write(p []byte) (int, error) {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	if t.ended {
		return 0, errors.New("tunnel: write after CloseWrite")
	}
	for sent := 0; sent < len(p); {
		n := min(len(p)-sent, ptywire.MaxData)
		if err := t.c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.TCPData, Data: p[sent : sent+n]})); err != nil {
			return sent, t.failed(err)
		}
		sent += n
	}
	return len(p), nil
}

// CloseWrite says that nothing more will be written.
func (t *Tunnel) CloseWrite() error {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	if t.ended {
		return nil
	}
	t.ended = true
	if err := t.c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.TCPEnd})); err != nil {
		return t.failed(err)
	}
	return nil
}

// Close ends the tunnel both ways.
func (t *Tunnel) Close() error {
	t.closed.Store(true)
	t.c.Close(ws.CloseNormal, "")
	return nil
}

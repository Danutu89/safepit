package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/ws"
)

// PTY is a command running in a terminal in a sandbox. One goroutine may Run it
// while others call Write and Resize.
type PTY struct {
	c *ws.Conn
}

// OpenPTY starts req in a new terminal of the sandbox. Ending ctx ends it.
func (c *Client) OpenPTY(ctx context.Context, id string, req proto.PTYStartRequest) (*PTY, error) {
	if err := checkText("command", append([]string{req.Shell, req.Cwd, req.Term}, req.Cmd...)...); err != nil {
		return nil, err
	}
	if err := checkTextMap("env", req.Env); err != nil {
		return nil, err
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxExecRequestBytes {
		return nil, &TooLargeError{What: "exec request", Size: int64(len(b)), Limit: MaxExecRequestBytes}
	}
	if id == "" || id == "." || id == ".." {
		return nil, fmt.Errorf("invalid sandbox id %q", id)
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
	conn, err := ws.Dial(ctx, rt, c.endpoint("/v1/sandboxes/"+url.PathEscape(id)+"/pty", nil), h, 2*ptywire.MaxData)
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
		return nil, fmt.Errorf("open terminal: %w", c.hideKey(err))
	}
	if err := conn.WriteText(b); err != nil {
		conn.Close(ws.CloseNormal, "")
		return nil, err
	}
	go conn.KeepAlive(30 * time.Second)
	return &PTY{conn}, nil
}

// Write sends p as typed input.
func (p *PTY) Write(b []byte) (int, error) {
	for sent := 0; sent < len(b); {
		n := min(len(b)-sent, ptywire.MaxData)
		if err := p.c.Write(ptywire.Append(nil, ptywire.Frame{Type: ptywire.Stdin, Data: b[sent : sent+n]})); err != nil {
			return sent, err
		}
		sent += n
	}
	return len(b), nil
}

// Resize tells the command the size of the terminal.
func (p *PTY) Resize(rows, cols uint16) error {
	return p.c.Write(ptywire.Append(nil, ptywire.ResizeFrame(rows, cols)))
}

// Run hands the output to out until the command ends, and returns its exit code.
func (p *PTY) Run(out func([]byte) error) (int, error) {
	defer p.Close()
	for {
		b, _, err := p.c.Read()
		var ce *ws.CloseError
		if errors.As(err, &ce) && ce.Reason != "" {
			return -1, errors.New(ce.Reason)
		}
		if err != nil {
			return -1, fmt.Errorf("the connection to the terminal was lost: %w", err)
		}
		f, err := ptywire.Parse(b)
		if err != nil {
			return -1, err
		}
		switch f.Type {
		case ptywire.Stdout:
			if err := out(f.Data); err != nil {
				return -1, err
			}
		case ptywire.Exit:
			return f.Code()
		case ptywire.Error:
			return -1, errors.New(strings.TrimSpace(string(f.Data)))
		}
	}
}

// Close ends the command, if it still runs.
func (p *PTY) Close() { p.c.Close(ws.CloseNormal, "") }

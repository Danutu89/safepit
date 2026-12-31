package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/ws"
)

const (
	// maxPTYMessage is the largest message of a client: its first one.
	maxPTYMessage = 1 << 20
	// ptyPing finds clients that are gone without a word.
	ptyPing = 30 * time.Second
)

// upgradeTransport is the way to the node for a connection that changes
// protocol, which HTTP/2 has no room for.
func (nc *nodeConn) upgradeTransport() http.RoundTripper {
	t, ok := nc.client.Transport.(*http.Transport)
	way, own := nc.client.Transport.(*nodeTransport)
	if own {
		t = way.Transport
	} else if !ok {
		return nc.client.Transport // a relay: always HTTP/1.1
	}
	t = t.Clone()
	t.ForceAttemptHTTP2 = false
	t.TLSNextProto = nil
	if t.TLSClientConfig != nil {
		t.TLSClientConfig.NextProtos = nil
	}
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	t.DisableKeepAlives = true // the connection is this session's only
	if own {
		return &nodeTransport{Transport: t, s: way.s, nc: way.nc}
	}
	return t
}

// handlePTY is a terminal in the sandbox over a WebSocket. The client's first
// message is a proto.PTYStartRequest as JSON text; after it, each binary
// message is one ptywire frame. The guest is called first, so that what goes
// wrong before the session is an ordinary HTTP answer.
func (s *Server) handlePTY(w http.ResponseWriter, r *http.Request) {
	sb, nc, err := s.loadSandbox(r)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if !ws.Requested(r) {
		w.Header().Set("Upgrade", "websocket")
		s.writeErr(w, r, &apiError{code: http.StatusUpgradeRequired, msg: "this endpoint is a WebSocket"})
		return
	}
	done, err := s.use(r.Context(), callerOf(r).own, nc, sb)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	defer done()
	s.usage(r.Context(), sb, "exec")
	guest, err := ptywire.Dial(r.Context(), nc.upgradeTransport(), nc.base+"/internal/v1/sandboxes/"+sb.ID+"/guest/v1/pty",
		nc.headers(r.Context()), ptywire.Protocol)
	if err != nil {
		s.writeErr(w, r, guestDialErr(nc, err, "this sandbox has no terminals: its template was built with an older guest-agent"))
		return
	}
	defer guest.Close()
	c, err := ws.Accept(w, r, maxPTYMessage)
	if err != nil {
		return // answered
	}
	defer c.Close(ws.CloseNormal, "")
	defer s.conns.add(sb.OwnerID, func() {
		c.Close(ws.ClosePolicy, "the owner was suspended")
		guest.Close()
	})()
	browserOf(r).atEnd(func(why string) {
		c.Close(ws.ClosePolicy, why)
		guest.Close()
	})
	go c.KeepAlive(ptyPing)
	out := newPTYWindow(c)
	go func() {
		// Whatever ends the client's side ends the command.
		defer guest.Close()
		defer close(out.gone)
		if msg := ptyFromClient(c, out.input(guest)); msg != "" {
			c.Close(ws.CloseProtocol, msg)
		}
	}()
	// Now, so that the answer comes before there is any output.
	if err := out.ping(); err != nil {
		return
	}
	for {
		f, err := ptywire.Read(guest)
		if err != nil {
			guest.Close()
			out.settle()
			c.Close(ws.CloseInternal, "the connection to the sandbox was lost")
			return
		}
		if err := out.write(ptywire.Append(nil, f)); err != nil {
			return
		}
		if f.Type == ptywire.Exit || f.Type == ptywire.Error {
			guest.Close() // it is over for the sandbox, whatever the client does
			out.settle()
			return
		}
	}
}

// ptyFromClient passes on what the client sends until it leaves; the message
// is what it did wrong.
func ptyFromClient(c *ws.Conn, guest io.Writer) string {
	b, text, err := c.Read()
	if err != nil {
		return ""
	}
	var req proto.PTYStartRequest
	if !text || json.Unmarshal(b, &req) != nil {
		return "the first message must be the JSON of what to start"
	}
	f, err := ptywire.StartFrame(req)
	if err != nil {
		return "bad start message"
	}
	for {
		if err := ptywire.Write(guest, f); err != nil {
			return ""
		}
		b, text, err := c.Read()
		if err != nil {
			return ""
		}
		if text {
			return "only the first message is text"
		}
		f, err = ptywire.Parse(b)
		if err != nil || (f.Type != ptywire.Stdin && f.Type != ptywire.Resize) {
			return "not a frame of a client"
		}
	}
}

// guestDialErr turns the answer of a node, or of a guest-agent, that did not
// upgrade the connection into the API's. old is what a guest-agent from before
// the endpoint gets.
func guestDialErr(nc *nodeConn, err error, old string) error {
	var se *ptywire.StatusError
	if !errors.As(err, &se) {
		return nc.unreachable(err)
	}
	defer se.Response.Body.Close()
	code := se.Response.StatusCode
	if code == http.StatusUnauthorized {
		return nc.unreachable(errNodeRefused)
	}
	var e proto.Error
	b, _ := io.ReadAll(io.LimitReader(se.Response.Body, 64<<10))
	if json.Unmarshal(b, &e) != nil || e.Error == "" {
		if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
			// The mux of a guest-agent from before the endpoint.
			return &apiError{code: http.StatusNotImplemented, msg: old}
		}
		return nc.unreachable(err)
	}
	if e.Blocked {
		return blockedErr(proto.StartsBlocked{Code: e.Code, Message: e.Error, URL: e.URL})
	}
	return &apiError{code: code, msg: e.Error}
}

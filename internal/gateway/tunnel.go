package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/ptywire"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/ws"
)

// maxTCPMessage is one ptywire frame of data.
const maxTCPMessage = ptywire.MaxData + 5

// handleTCPTunnel is a TCP connection to 127.0.0.1:{port} in the sandbox over
// a WebSocket: each binary message, both ways, is one ptywire frame of
// ptywire.TCPProtocol. The guest connects to the port first, so that a closed
// one is an ordinary HTTP answer. While it is open the sandbox doesn't pause;
// it ends when its API key is revoked.
func (s *Server) handleTCPTunnel(w http.ResponseWriter, r *http.Request) {
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port <= 0 || port > 65535 || strconv.Itoa(port) != r.PathValue("port") {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "bad port: a number from 1 to 65535"})
		return
	}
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
	s.usage(r.Context(), sb, "tunnel")
	guest, err := ptywire.Dial(r.Context(), nc.upgradeTransport(),
		nc.base+"/internal/v1/sandboxes/"+sb.ID+"/guest/v1/tcp/"+strconv.Itoa(port),
		nc.headers(r.Context()), ptywire.TCPProtocol)
	if err != nil {
		s.writeErr(w, r, guestDialErr(nc, err, "this sandbox has no TCP tunnels: its template was built with an older guest-agent; rebuild the template"))
		return
	}
	defer guest.Close()
	c, err := ws.Accept(w, r, maxTCPMessage)
	if err != nil {
		return // answered
	}
	defer c.Close(ws.CloseNormal, "")
	defer s.conns.add(sb.OwnerID, func() {
		c.Close(ws.ClosePolicy, "the owner was suspended")
		guest.Close()
	})()
	go c.KeepAlive(ptyPing)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go s.watchTunnelKey(ctx, callerOf(r), func() {
		c.Close(ws.ClosePolicy, "the API key was revoked")
		guest.Close()
	})
	var clientEnded atomic.Bool
	// The client's frames and the pongs both go to the guest.
	toGuest := &lockedWriter{w: guest}
	go func() {
		// Whatever ends the client's side ends the connection to the port.
		defer guest.Close()
		if msg := tcpFromClient(c, toGuest, &clientEnded); msg != "" {
			c.Close(ws.CloseProtocol, msg)
		}
	}()
	guestEnded := false
	for {
		f, err := ptywire.Read(guest)
		if errors.Is(err, io.EOF) && guestEnded && clientEnded.Load() {
			return // both sides are done: a normal close
		}
		if err != nil {
			c.Close(ws.CloseInternal, "the connection to the sandbox was lost")
			return
		}
		if f.Type == ptywire.TCPPing {
			// The gateway is what the guest asks after: the client's own
			// connection has a keepalive of its own.
			if err := ptywire.Write(toGuest, ptywire.Frame{Type: ptywire.TCPPong}); err != nil {
				return
			}
			continue
		}
		if f.Type != ptywire.TCPData && f.Type != ptywire.TCPEnd && f.Type != ptywire.TCPError {
			c.Close(ws.CloseInternal, "the sandbox broke the protocol")
			return
		}
		if err := c.Write(ptywire.Append(nil, f)); err != nil {
			return
		}
		switch f.Type {
		case ptywire.TCPEnd:
			guestEnded = true
		case ptywire.TCPError:
			return
		}
	}
}

// lockedWriter lets two goroutines write whole frames to one connection.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// tcpFromClient passes on the client's frames until it leaves; the message is
// what it did wrong.
func tcpFromClient(c *ws.Conn, guest io.Writer, ended *atomic.Bool) string {
	for {
		b, text, err := c.Read()
		if err != nil {
			return ""
		}
		if text {
			return "a tunnel takes binary messages only"
		}
		f, err := ptywire.Parse(b)
		if err != nil || (f.Type != ptywire.TCPData && f.Type != ptywire.TCPEnd) || ended.Load() {
			return "not a frame of a tunnel's client"
		}
		if f.Type == ptywire.TCPEnd {
			ended.Store(true)
		}
		if err := ptywire.Write(guest, f); err != nil {
			return ""
		}
	}
}

// watchTunnelKey calls revoked once what c came with no longer opens anything, checking
// every TunnelKeyCheck until ctx ends. A store that doesn't answer keeps the
// tunnel: that is not a revocation.
func (s *Server) watchTunnelKey(ctx context.Context, c caller, revoked func()) {
	t := time.NewTicker(s.cfg.TunnelKeyCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.linkWorks(cctx, c.tokenID)
		cancel()
		if errors.Is(err, store.ErrNotFound) {
			revoked()
			return
		}
		if err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "tunnel: the API key can't be checked", "err", err)
		}
	}
}

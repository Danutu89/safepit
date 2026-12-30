package guest

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/ptywire"
)

const (
	// tcpDialWait bounds the connection to the port, which is on loopback.
	tcpDialWait = 5 * time.Second
	// tcpPingEvery is how often a tunnel pings its client; after tcpPingMiss
	// pings without an answer it is closed.
	tcpPingEvery = 20 * time.Second
	tcpPingMiss  = 3
)

// parsePort is a TCP port as a path says it: digits only, 1 to 65535.
func parsePort(s string) (int, bool) {
	p, err := strconv.Atoi(s)
	if err != nil || p <= 0 || p > 65535 || strconv.Itoa(p) != s {
		return 0, false
	}
	return p, true
}

// handleTCP connects the client to PreviewHost:{port}, for as long as either
// side sends. The port is connected to before the 101, so that a closed one is
// an ordinary answer. Being an active request, it keeps the sandbox from
// pausing.
func (s *Server) handleTCP(w http.ResponseWriter, r *http.Request) {
	port, ok := parsePort(r.PathValue("port"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "bad port: a number from 1 to 65535")
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), ptywire.TCPProtocol) {
		_, _ = ptywire.Upgrade(w, r, ptywire.TCPProtocol) // answers 426
		return
	}
	d := net.Dialer{Timeout: tcpDialWait}
	target, err := d.DialContext(r.Context(), "tcp", net.JoinHostPort(s.cfg.PreviewHost, strconv.Itoa(port)))
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Sprintf("nothing is listening on port %d in the sandbox", port))
		return
	}
	defer target.Close()
	conn, err := ptywire.Upgrade(w, r, ptywire.TCPProtocol)
	if err != nil {
		return
	}
	defer conn.Close()
	s.pipeTCP(conn, target, port)
}

// errTCPClient is a client that broke the protocol.
var errTCPClient = errors.New("not a frame of a tunnel's client")

// lockedWriter lets the port's side and the pings write frames to one
// connection.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// pipeTCP copies both ways until both have ended (TCPEnd from the client and
// EOF from the port), one side fails, or the client stops answering pings.
func (s *Server) pipeTCP(conn io.ReadWriteCloser, target net.Conn, port int) {
	w := &lockedWriter{w: conn}
	var pong atomic.Int64
	pong.Store(time.Now().UnixNano())
	clientEnded := make(chan struct{})
	in := make(chan error, 1)
	go func() { in <- s.tcpFromClient(conn, target, clientEnded, &pong) }()
	out := make(chan error, 1)
	go func() { out <- s.tcpToClient(w, target, port) }()
	stop, dead := make(chan struct{}), make(chan struct{})
	defer close(stop)
	go s.pingTCP(w, &pong, stop, dead)

	ended, inDone, outDone := false, false, false
	// abort ends both sides and waits for what still runs. conn first, so
	// that the closed port is no TCPError.
	abort := func() {
		conn.Close()
		target.Close()
		if !inDone {
			<-in
		}
		if !outDone {
			<-out
		}
	}
	for {
		select {
		case <-clientEnded:
			clientEnded, ended = nil, true
		case err := <-out:
			outDone = true
			if err != nil {
				abort() // the error frame went first
				return
			}
		case <-in:
			// The client left, or broke the protocol: whatever the port was
			// still sending has nobody to go to.
			inDone = true
			abort()
			return
		case <-dead:
			abort()
			return
		}
		if ended && outDone {
			conn.Close() // ends tcpFromClient
			<-in
			return
		}
	}
}

// pingTCP pings the client every tcpPing, and closes dead once it didn't
// answer for tcpPingMiss of them, or a ping can't be written. The pings are
// not written in this goroutine: while the port sends to a client that doesn't
// read, a write blocks, and the deadline has to be checked all the same. One
// ping at a time: none is added while one is blocked, and closing the
// connection ends it.
func (s *Server) pingTCP(w io.Writer, pong *atomic.Int64, stop <-chan struct{}, dead chan<- struct{}) {
	t := time.NewTicker(s.tcpPing)
	defer t.Stop()
	wrote := make(chan error, 1)
	writing := false
	for {
		select {
		case <-stop:
			return
		case err := <-wrote:
			writing = false
			if err != nil {
				close(dead)
				return
			}
			continue
		case <-t.C:
		}
		if time.Since(time.Unix(0, pong.Load())) > tcpPingMiss*s.tcpPing {
			close(dead)
			return
		}
		if !writing {
			writing = true
			go func() { wrote <- ptywire.Write(w, ptywire.Frame{Type: ptywire.TCPPing}) }()
		}
	}
}

// tcpFromClient writes the client's data to the port. After its TCPEnd only
// pongs may come.
func (s *Server) tcpFromClient(conn io.Reader, target net.Conn, ended chan<- struct{}, pong *atomic.Int64) error {
	done := false
	for {
		f, err := ptywire.Read(conn)
		if err != nil {
			return err
		}
		switch {
		case f.Type == ptywire.TCPPong:
			pong.Store(time.Now().UnixNano())
		case f.Type == ptywire.TCPData && !done:
			s.touch()
			// The pongs come after this data. While the port doesn't take it,
			// they can't be read, which says nothing about the client.
			pong.Store(math.MaxInt64)
			_, err := target.Write(f.Data)
			pong.Store(time.Now().UnixNano())
			if err != nil {
				return err
			}
		case f.Type == ptywire.TCPEnd && !done:
			done = true
			closeWrite(target)
			close(ended)
		default:
			return errTCPClient
		}
	}
}

// tcpToClient sends what the port says, then TCPEnd at its EOF. Any other
// error is a TCPError and the end of the tunnel.
func (s *Server) tcpToClient(conn io.Writer, target net.Conn, port int) error {
	buf := make([]byte, 32<<10)
	for {
		n, err := target.Read(buf)
		if n > 0 {
			s.touch()
			if werr := ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPData, Data: buf[:n]}); werr != nil {
				return werr
			}
		}
		if errors.Is(err, io.EOF) {
			return ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPEnd})
		}
		if err != nil {
			msg := fmt.Sprintf("the connection to port %d in the sandbox was lost: %v", port, err)
			_ = ptywire.Write(conn, ptywire.Frame{Type: ptywire.TCPError, Data: []byte(strings.ToValidUTF8(msg, "?"))})
			return err
		}
	}
}

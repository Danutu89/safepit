package guest

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
)

// EgressForwarder relays TCP connections to an upstream dialer. Inside a
// NIC-less VM it listens on loopback (HTTP_PROXY=http://127.0.0.1:3128) and
// dials the host egress proxy over vsock (vsock:2:10001).
type EgressForwarder struct {
	ln   net.Listener
	dial func(ctx context.Context, in net.Conn) (net.Conn, error)

	ctx    context.Context
	cancel context.CancelFunc

	wg sync.WaitGroup

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

// NewEgressForwarder starts forwarding every connection accepted on ln
// through dial. Close stops the listener and every active connection.
func NewEgressForwarder(ln net.Listener, dial func(context.Context) (net.Conn, error)) *EgressForwarder {
	return newForwarder(ln, func(ctx context.Context, _ net.Conn) (net.Conn, error) { return dial(ctx) })
}

// newForwarder is NewEgressForwarder with a dial that may look at the accepted
// connection.
func newForwarder(ln net.Listener, dial func(context.Context, net.Conn) (net.Conn, error)) *EgressForwarder {
	ctx, cancel := context.WithCancel(context.Background())
	f := &EgressForwarder{
		ln:     ln,
		dial:   dial,
		ctx:    ctx,
		cancel: cancel,
		conns:  map[net.Conn]struct{}{},
	}
	f.wg.Add(1)
	go f.serve()
	return f
}

// Addr is the address the forwarder accepts connections on.
func (f *EgressForwarder) Addr() net.Addr { return f.ln.Addr() }

func (f *EgressForwarder) serve() {
	defer f.wg.Done()
	for {
		c, err := f.ln.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return
		}
		if !f.track(c) {
			c.Close()
			return
		}
		f.wg.Add(1)
		go f.handle(c)
	}
}

func (f *EgressForwarder) handle(in net.Conn) {
	defer f.wg.Done()
	defer in.Close()
	defer f.untrack(in)

	out, err := f.dial(f.ctx, in)
	if err != nil {
		// Closed with a reset: the program sees a failed connection, not an
		// empty answer.
		if tc, ok := in.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		return
	}
	if !f.track(out) {
		out.Close()
		return
	}
	defer out.Close()
	defer f.untrack(out)

	var both sync.WaitGroup
	both.Add(2)
	go func() {
		defer both.Done()
		_, _ = io.Copy(out, in)
		closeWrite(out)
	}()
	go func() {
		defer both.Done()
		_, _ = io.Copy(in, out)
		closeWrite(in)
	}()
	both.Wait()
}

func (f *EgressForwarder) track(c net.Conn) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false
	}
	f.conns[c] = struct{}{}
	return true
}

func (f *EgressForwarder) untrack(c net.Conn) {
	f.mu.Lock()
	delete(f.conns, c)
	f.mu.Unlock()
}

// Close stops the listener, cancels in-flight dials and closes every active
// connection. It waits until all forwarder goroutines have returned.
func (f *EgressForwarder) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		f.wg.Wait()
		return nil
	}
	f.closed = true
	f.mu.Unlock()

	f.cancel()
	err := f.ln.Close()

	f.mu.Lock()
	conns := make([]net.Conn, 0, len(f.conns))
	for c := range f.conns {
		conns = append(conns, c)
	}
	f.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
	f.wg.Wait()
	return err
}

type closeWriter interface {
	CloseWrite() error
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(closeWriter); ok {
		_ = cw.CloseWrite()
	}
}

// EgressEnv returns the proxy environment variables that send sandbox
// commands through the local egress forwarder. Variables already present
// according to lookup (normally os.LookupEnv) are left untouched.
func EgressEnv(proxyURL string, lookup func(string) (string, bool)) map[string]string {
	env := map[string]string{}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if _, ok := lookup(k); !ok {
			env[k] = proxyURL
		}
	}
	if _, ok := lookup("NO_PROXY"); !ok {
		env["NO_PROXY"] = "localhost,127.0.0.1"
	}
	return env
}

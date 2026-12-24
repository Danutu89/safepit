// Package transport abstracts how the host reaches the guest-agent and how
// the guest-agent listens: a Unix socket in local dev, virtio-vsock inside a
// Firecracker microVM. The HTTP/JSON protocol on top is identical.
//
// Address forms:
//
//	unix:/path/to/agent.sock   Unix domain socket (local dev, gVisor)
//	tcp:127.0.0.1:7000         TCP (tests, debugging)
//	vsock:10000                Listen: AF_VSOCK on the guest side (production)
//	vsock:CID:PORT             Dial: guest-initiated AF_VSOCK connection
//	                           (CID 2 = VMADDR_CID_HOST, the host)
package transport

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// VMADDRCIDHost is the vsock CID of the host side (Linux VMADDR_CID_HOST).
// A guest dials host listeners with vsock:2:PORT.
const VMADDRCIDHost uint32 = 2

// ErrVsockUnsupported is returned where AF_VSOCK is not available in this
// build (everything except Linux).
var ErrVsockUnsupported = errors.New("transport: vsock not available on this platform (use unix: or tcp: locally)")

// Listen opens a listener for an address of the form scheme:target.
func Listen(addr string) (net.Listener, error) {
	scheme, target, err := split(addr)
	if err != nil {
		return nil, err
	}
	switch scheme {
	case "unix":
		_ = os.Remove(target) // a stale socket from a previous run
		return net.Listen("unix", target)
	case "tcp":
		return net.Listen("tcp", target)
	case "vsock":
		port, err := strconv.ParseUint(target, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("transport: bad vsock port %q", target)
		}
		return listenVsock(uint32(port))
	}
	return nil, fmt.Errorf("transport: unknown scheme %q", scheme)
}

// Dial connects to an address of the form scheme:target.
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	scheme, target, err := split(addr)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	switch scheme {
	case "unix", "tcp":
		return d.DialContext(ctx, scheme, target)
	case "vsock":
		cidStr, portStr, ok := strings.Cut(target, ":")
		if !ok {
			return nil, fmt.Errorf("transport: bad vsock address %q (want CID:PORT)", target)
		}
		cid, err := strconv.ParseUint(cidStr, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("transport: bad vsock cid %q", cidStr)
		}
		port, err := strconv.ParseUint(portStr, 10, 32)
		if err != nil || port == 0 {
			return nil, fmt.Errorf("transport: bad vsock port %q", portStr)
		}
		return DialVsock(ctx, uint32(cid), uint32(port))
	}
	return nil, fmt.Errorf("transport: cannot dial scheme %q", scheme)
}

// DialFirecrackerVsock connects from the host to a guest vsock port through
// Firecracker's vsock Unix socket (the `uds_path` of the vsock device), using
// its text handshake: "CONNECT <port>\n" -> "OK <host_port>\n".
func DialFirecrackerVsock(ctx context.Context, udsPath string, port uint32) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", udsPath)
	if err != nil {
		return nil, err
	}
	return FirecrackerHandshake(ctx, c, port)
}

// FirecrackerHandshake is DialFirecrackerVsock on a connection that is already
// open to Firecracker's vsock socket. It closes c when the handshake fails.
func FirecrackerHandshake(ctx context.Context, c net.Conn, port uint32) (net.Conn, error) {
	fail := func(err error) (net.Conn, error) {
		c.Close()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("transport: vsock handshake: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	} else {
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	if _, err := fmt.Fprintf(c, "CONNECT %d\n", port); err != nil {
		return fail(err)
	}
	// The other side is the VMM, which a guest may have broken into: a line
	// longer than the buffer is an error, not more memory.
	br := bufio.NewReader(c)
	line, err := br.ReadSlice('\n')
	if err != nil {
		return fail(err)
	}
	if !bytes.HasPrefix(line, []byte("OK ")) {
		return fail(fmt.Errorf("refused: %.100q", bytes.TrimSpace(line)))
	}
	if !stop() {
		return fail(context.Canceled)
	}
	_ = c.SetDeadline(time.Time{})
	return &bufferedConn{Conn: c, r: br}, nil
}

// HTTPClient returns an http.Client whose every request goes through dial,
// whatever the URL host is. Use it with a URL like http://guest/v1/status.
func HTTPClient(dial func(ctx context.Context) (net.Conn, error)) *http.Client {
	return &http.Client{Transport: RoundTripper(dial)}
}

// RoundTripper is the transport behind HTTPClient.
func RoundTripper(dial func(ctx context.Context) (net.Conn, error)) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		},
		MaxIdleConns:        16,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true,
		ForceAttemptHTTP2:   false,
		MaxIdleConnsPerHost: 16,
	}
}

func split(addr string) (string, string, error) {
	scheme, target, ok := strings.Cut(addr, ":")
	if !ok || target == "" {
		return "", "", fmt.Errorf("transport: address %q must be scheme:target", addr)
	}
	return scheme, target, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// CheckStatus refuses an answer whose status net/http can't pass on: its
// WriteHeader panics below 100, and what runs in a sandbox can answer with
// one. For httputil.ReverseProxy.ModifyResponse.
func CheckStatus(resp *http.Response) error {
	if resp.StatusCode < 100 {
		return fmt.Errorf("bad response status %q", resp.Status)
	}
	return nil
}

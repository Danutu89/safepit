package handover

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/transport"
)

// A process that has handed over still gets requests: on connections that
// clients keep open, and through tunnels that a gateway had parked. It sends
// them on to the process that took over, over a Unix socket of that one, which
// only this user can reach. The headers below say there what is lost on the
// way. They are read only from that socket, and taken out of whatever else
// comes.
const (
	headerPrefix = "X-Safepit-Handover-"
	headerDoor   = headerPrefix + "Door"   // which handler it is for
	headerRemote = headerPrefix + "Remote" // the address of the client
	headerTLS    = headerPrefix + "Tls"    // the server name, when it came over TLS
	headerVouch  = headerPrefix + "Vouched"
)

// vouched marks a request that the old process checked with what it knew: a
// token that was good for it.
type vouched struct{}

// Vouched reports whether r came from the process that handed over, which had
// accepted its token.
func Vouched(r *http.Request) bool { return r.Context().Value(vouched{}) != nil }

// Vouch returns r as one whose token is good, for a Forward.
func Vouch(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), vouched{}, true))
}

// Forward sends requests on to the process that took over.
type Forward struct {
	transport *http.Transport
	path      string
}

// NewForward returns the way to the process that serves its doors on path.
func NewForward(path string) *Forward {
	return &Forward{path: path, transport: &http.Transport{
		DialContext:        func(ctx context.Context, _, _ string) (net.Conn, error) { return Dial(ctx, path) },
		DisableCompression: true,
		MaxIdleConns:       64, MaxIdleConnsPerHost: 64, IdleConnTimeout: 30 * time.Second,
	}}
}

// Close closes the connections that nothing uses.
func (f *Forward) Close() { f.transport.CloseIdleConnections() }

// RoundTrip sends a request of this process itself to a door. Its URL needs only
// a path.
func (f *Forward) RoundTrip(door string, req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme, r.URL.Host = "http", "handover"
	dropHeaders(r.Header)
	r.Header.Set(headerDoor, door)
	return f.transport.RoundTrip(r)
}

// Door returns the handler that sends requests to the door of that name.
func (f *Forward) Door(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rp := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL = &url.URL{Scheme: "http", Host: "handover", Path: pr.In.URL.Path, RawPath: pr.In.URL.RawPath,
					RawQuery: pr.In.URL.RawQuery, ForceQuery: pr.In.URL.ForceQuery}
				pr.Out.Host = pr.In.Host
				// The proxy takes these out, and here they are the client's.
				for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
					if v, ok := pr.In.Header[h]; ok {
						pr.Out.Header[h] = v
					}
				}
				dropHeaders(pr.Out.Header)
				pr.Out.Header.Set(headerDoor, name)
				pr.Out.Header.Set(headerRemote, pr.In.RemoteAddr)
				if pr.In.TLS != nil {
					pr.Out.Header.Set(headerTLS, strconv.Quote(pr.In.TLS.ServerName))
				}
				if Vouched(pr.In) {
					pr.Out.Header.Set(headerVouch, "1")
				}
			},
			Transport:     f.transport,
			FlushInterval: -1,
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				w.WriteHeader(http.StatusBadGateway)
			},
		}
		transport.FullDuplex(w)
		if r.Header.Get("Upgrade") == "" {
			// The next request on this connection goes to the new process at once.
			// Over HTTP/2 the server answers with a GOAWAY.
			w.Header().Set("Connection", "close")
		}
		rp.ServeHTTP(w, r)
	})
}

func dropHeaders(h http.Header) {
	for k := range h {
		if strings.HasPrefix(k, headerPrefix) {
			delete(h, k)
		}
	}
}

// Dial opens a connection of another kind than a request to the process that
// took over: its handler for this door hijacks it.
func (f *Forward) Dial(ctx context.Context, door, path string) (net.Conn, error) {
	c, err := Dial(ctx, f.path)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	req := &http.Request{Method: http.MethodPost, URL: &url.URL{Path: path}, Host: "handover", Header: http.Header{
		headerDoor: {door}, "Connection": {"Upgrade"}, "Upgrade": {"safepit-handover"}}}
	if err := req.Write(c); err != nil {
		c.Close()
		return nil, err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		c.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		c.Close()
		return nil, errors.New("handover: the process that took over answers " + resp.Status)
	}
	return &bufConn{UnixConn: c, r: br}, nil
}

type bufConn struct {
	*net.UnixConn
	r *bufio.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// Splice answers a Dial and joins its connection with other, until one of them
// ends.
func Splice(w http.ResponseWriter, other net.Conn) error {
	c, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		other.Close()
		return err
	}
	buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: safepit-handover\r\n\r\n")
	if err := buf.Flush(); err != nil {
		c.Close()
		other.Close()
		return err
	}
	done := make(chan struct{}, 2)
	join := func(dst net.Conn, src io.Reader) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go join(other, buf)
	go join(c, other)
	<-done
	<-done
	c.Close()
	other.Close()
	return nil
}

// Doors is the handler of the private socket: each door is a handler of this
// process, for what the one before it sends on.
func Doors(doors map[string]http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := doors[r.Header.Get(headerDoor)]
		if h == nil {
			http.Error(w, "no such door", http.StatusNotFound)
			return
		}
		ctx := r.Context()
		if r.Header.Get(headerVouch) != "" {
			ctx = context.WithValue(ctx, vouched{}, true)
		}
		r = r.WithContext(ctx)
		if a := r.Header.Get(headerRemote); a != "" {
			r.RemoteAddr = a
		}
		if s := r.Header.Get(headerTLS); s != "" {
			name, _ := strconv.Unquote(s)
			r.TLS = &tls.ConnectionState{Version: tls.VersionTLS13, HandshakeComplete: true, ServerName: name}
		}
		r.Header = r.Header.Clone()
		dropHeaders(r.Header)
		h.ServeHTTP(w, r)
	})
}

// Door is a handler that serves until it is moved: then it sends everything on.
type Door struct {
	name string
	h    http.Handler
	to   atomic.Pointer[Forward]
	open atomic.Int64
}

// NewDoor returns the door of that name to h.
func NewDoor(name string, h http.Handler) *Door { return &Door{name: name, h: h} }

// Move has every request from now on sent to f.
func (d *Door) Move(f *Forward) { d.to.Store(f) }

// Open is how many requests that were sent on have not ended.
func (d *Door) Open() int { return int(d.open.Load()) }

func (d *Door) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f := d.to.Load(); f != nil {
		d.open.Add(1)
		defer d.open.Add(-1)
		f.Door(d.name).ServeHTTP(w, r)
		return
	}
	d.h.ServeHTTP(w, r)
}

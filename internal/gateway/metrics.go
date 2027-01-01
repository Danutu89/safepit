package gateway

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/metrics"
	"github.com/Danutu89/safepit/internal/openset"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/telemetry"
)

// counted has the requests to h be counted, if there is somebody to count for.
// The route is that of routed, or how a preview is called.
func (s *Server) counted(h http.Handler) http.Handler {
	m := s.cfg.Metrics
	if m == nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		port, _, preview := s.parsePreviewHost(r.Host)
		c := &countedWriter{ResponseWriter: w, m: m, began: time.Now(), ctx: r.Context()}
		if preview || !strings.HasPrefix(r.URL.Path, "/internal/") { // else of a node, whose tunnels carry what is counted already
			kind := requestKind(r, preview, port)
			if preview {
				c.route = kind
			} else if kind == openset.Other && isFiles(r.URL.Path) {
				kind = "files"
			}
			c.bytes = m.Bytes(kind)
			if r.Body != nil && r.Body != http.NoBody {
				r.Body = metrics.CountBody(r.Body, c.bytes.In)
			}
		}
		defer c.done()
		h.ServeHTTP(c, r)
	})
}

func isFiles(path string) bool {
	rest, ok := strings.CutPrefix(path, "/v1/sandboxes/")
	_, what, _ := strings.Cut(rest, "/")
	return ok && (what == "files" || strings.HasPrefix(what, "files/"))
}

// routed has counted know the pattern that mux finds for a request, and names
// its span after it.
func (s *Server) routed(mux *http.ServeMux) http.Handler {
	if s.cfg.Metrics == nil && telemetry.Current() == nil {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, ok := w.(*countedWriter); ok {
			c.req = r
		}
		if telemetry.SpanFrom(r.Context()) != nil {
			if _, pattern := mux.Handler(r); pattern != "" {
				telemetry.Route(r, pattern)
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// countedWriter counts the answer to one request.
type countedWriter struct {
	http.ResponseWriter
	m     *metrics.Gateway
	bytes *metrics.Traffic // nil: not counted
	began time.Time
	ctx   context.Context
	route string        // of a preview, else ""
	req   *http.Request // the one that the mux gets, which notes the pattern there

	answered bool
	own      bool // the answer is the gateway's, not that of an app
}

// Unwrap is for http.ResponseController.
func (c *countedWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// begins counts the request, now that its answer has this status: a terminal
// may stay open for days.
func (c *countedWriter) begins(status int) {
	if c.answered {
		return
	}
	c.answered = true
	name := c.route
	if name == "" {
		name = metrics.Other
		if c.req != nil && c.req.Pattern != "" {
			name = c.req.Pattern
		}
	}
	route, took := c.m.Route(name), time.Since(c.began)
	switch {
	case status >= 500 && c.ctx.Err() != nil:
		route.Gone()
	case status >= 500 && c.route != "" && !c.own:
		route.AppFailed(took)
	default:
		route.Answered(status, took)
	}
}

func (c *countedWriter) done() {
	if c.answered {
		return
	}
	if c.ctx.Err() != nil {
		c.begins(http.StatusInternalServerError) // nobody got it
		return
	}
	c.begins(http.StatusOK) // as net/http does
}

// ownAnswer notes that what is written to w next is an answer of the gateway.
func ownAnswer(w http.ResponseWriter) {
	if c, ok := w.(*countedWriter); ok {
		c.own = true
	}
}

func (c *countedWriter) WriteHeader(status int) {
	if status >= 200 || status == http.StatusSwitchingProtocols {
		c.begins(status)
	}
	c.ResponseWriter.WriteHeader(status)
}

func (c *countedWriter) Write(b []byte) (int, error) {
	c.begins(http.StatusOK)
	n, err := c.ResponseWriter.Write(b)
	if c.bytes != nil {
		c.bytes.Out.Add(uint64(n))
	}
	return n, err
}

func (c *countedWriter) FlushError() error {
	c.begins(http.StatusOK)
	return http.NewResponseController(c.ResponseWriter).Flush()
}

func (c *countedWriter) Flush() { _ = c.FlushError() }

func (c *countedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(c.ResponseWriter).Hijack()
	if err != nil {
		return conn, rw, err
	}
	c.begins(http.StatusSwitchingProtocols)
	if c.bytes == nil {
		return conn, rw, nil
	}
	cc := &countedConn{Conn: conn, bytes: c.bytes}
	// What came right after the request is in rw already, and not counted yet.
	early := rw.Reader.Buffered()
	c.bytes.In.Add(uint64(early))
	head, _ := rw.Reader.Peek(early)
	in := bufio.NewReaderSize(io.MultiReader(strings.NewReader(string(head)), cc), max(4096, early))
	_, _ = in.Peek(early) // so that it is what Buffered says
	return cc, bufio.NewReadWriter(in, bufio.NewWriter(cc)), nil
}

// countedConn is the connection of a terminal, a tunnel or a WebSocket.
type countedConn struct {
	net.Conn
	bytes *metrics.Traffic
}

// NetConn is for what looks for the socket (transport.Unsent).
func (c *countedConn) NetConn() net.Conn { return c.Conn }

func (c *countedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.bytes.In.Add(uint64(max(n, 0)))
	return n, err
}

func (c *countedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.bytes.Out.Add(uint64(max(n, 0)))
	return n, err
}

// CloseWrite ends one direction, where the connection can.
func (c *countedConn) CloseWrite() error {
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return nil
}

// ---- What there is now ----

const (
	// totalsEvery is how often the database is asked at most, whoever scrapes.
	totalsEvery   = 10 * time.Second
	totalsTimeout = 3 * time.Second
)

// ShowMetrics has r show what this gateway has when it is asked.
func (s *Server) ShowMetrics(r *metrics.Registry) {
	m := s.cfg.Metrics
	if m == nil {
		return
	}
	var at time.Time
	r.OnScrape(func(ctx context.Context) {
		s.showTunnels(m)
		if s.cfg.Store == nil || !at.IsZero() && time.Since(at) < totalsEvery {
			return
		}
		ctx, cancel := context.WithTimeout(ctx, totalsTimeout)
		defer cancel()
		if err := s.showTotals(ctx, m); err != nil {
			s.log.WarnContext(ctx, "metrics: the database could not be asked what it has", "err", err)
			m.StoreUp.Set(0)
			for _, g := range []*metrics.Gauges{m.Nodes, m.HeartbeatAge, m.Sandboxes, m.Queued, m.Webhooks, m.WebhooksLate} {
				g.Forget() // not known is not 0
			}
			return
		}
		at = time.Now()
		m.StoreUp.Set(1)
	})
}

func (s *Server) showTunnels(m *metrics.Gateway) {
	connected, free, least, waiters := 0, 0, -1, 0
	for _, nc := range s.nodes.all() {
		if nc.isClosed() {
			continue
		}
		waiters += int(nc.waiting.Load())
		if nc.pool == nil {
			connected++
			continue
		}
		n := len(nc.pool)
		if n > 0 {
			connected++
		}
		if free += n; least < 0 || n < least {
			least = n
		}
	}
	m.NodesConnected.Set(float64(connected))
	m.TunnelsFree.Set(float64(free))
	if m.TunnelsFreeMin.Forget(); least >= 0 {
		m.TunnelsFreeMin.Set(float64(least))
	}
	m.TunnelWaiters.Set(float64(waiters))
}

func (s *Server) showTotals(ctx context.Context, m *metrics.Gateway) error {
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	count := map[string]map[string]int{"installation": {}, "owners": {}}
	oldest := time.Duration(-1)
	for _, n := range nodes {
		of := "installation"
		if n.OwnerID != "" {
			of = "owners"
		}
		state := nodeState(n, now)
		count[of][state]++
		if of == "installation" && state != "revoked" {
			oldest = max(oldest, now.Sub(n.LastHeartbeat), 0)
		}
	}
	for of, states := range count {
		for _, state := range []string{"ready", "cordoned", "draining", "silent", "revoked"} {
			m.Nodes.Set(float64(states[state]), of, state)
		}
	}
	if m.HeartbeatAge.Forget(); oldest >= 0 {
		m.HeartbeatAge.Set(oldest.Seconds())
	}
	st, ok := s.cfg.Store.(store.Totaler)
	if !ok {
		return nil
	}
	t, err := st.Totals(ctx)
	if err != nil {
		return err
	}
	m.Sandboxes.SetAll(t.Sandboxes)
	m.Queued.Set(float64(t.Queued))
	m.Webhooks.Set(float64(t.Deliveries))
	late := time.Duration(0)
	if !t.FirstDue.IsZero() {
		late = max(now.Sub(t.FirstDue), 0)
	}
	m.WebhooksLate.Set(late.Seconds())
	return nil
}

// nodeState is how a node is, for the metrics.
func nodeState(n store.Node, now time.Time) string {
	switch {
	case n.State == "revoked":
		return "revoked"
	case now.Sub(n.LastHeartbeat) > NodeTTL:
		return "silent"
	case n.State == "draining":
		return "draining"
	case n.Cordoned, n.State == "closed":
		return "cordoned"
	}
	return "ready"
}

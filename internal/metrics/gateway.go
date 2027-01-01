package metrics

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// Durations of requests and of work on sandboxes, in seconds.
var (
	requestBounds = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}
	queryBounds   = []float64{.0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 5}
	workBounds    = []float64{.025, .05, .1, .25, .5, 1, 2.5, 5, 10, 20, 30, 60, 120}
)

// Values of the label code of an answer besides 1xx to 5xx.
const (
	CodeGone = "gone" // the client left before the answer, which is no failure
	CodeApp  = "app"  // the app behind a preview failed, not Safepit
)

// Kinds of connections and of bytes. All but Files are those of openset.
var (
	openKinds = []string{"exec", "terminal", "tunnel", "preview", "desktop", "relay", "egress", Other}
	byteKinds = []string{"exec", "terminal", "tunnel", "preview", "desktop", "files", Other}
	codes     = []string{"1xx", "2xx", "3xx", "4xx", "5xx", CodeGone, CodeApp, Other}
	direction = Label{"direction", []string{"in", "out"}}
	// The states of proto, which a sandbox can be shown in.
	states = Label{"state", []string{"creating", "running", "paused", "hibernated", "error", "lost", Other}}
)

// Gateway is what a gateway counts. nil counts nothing.
type Gateway struct {
	requests  *Counters
	durations *Histograms
	routes    sync.Map // pattern -> *Route
	bytes     map[string]*Traffic
	relayed   map[string]*Counter
	relayTook *Histogram
	lost      *Counters
	errors    *Counters

	Nodes *Gauges
	// Of this gateway, not of all replicas.
	NodesConnected, TunnelsFree, TunnelsFreeMin, TunnelWaiters *Gauges
	// From the database: the same on every replica.
	StoreUp, Sandboxes, Queued, Webhooks, WebhooksLate, HeartbeatAge *Gauges
}

// OpenConnections is what a process and those before it have open, by the kinds
// of openset.
func OpenConnections(r *Registry) *Gauges {
	return r.Gauge("safepit_open_connections",
		"What clients and sandboxes have open, by kind, also in the processes that handed over to this one.", Label{"kind", openKinds})
}

// NewGateway adds what a gateway counts to r.
func NewGateway(r *Registry) *Gateway {
	if r == nil {
		return nil
	}
	g := &Gateway{
		requests: r.Counter("safepit_http_requests_total",
			"Requests of clients and nodes by route and by the class of the answer. gone: the client left first. app: the app behind a preview answered 5xx.",
			Label{Name: "route"}, Label{"code", codes}),
		durations: r.Histogram("safepit_http_request_duration_seconds",
			"How long until the answer to a request began.", requestBounds, Label{Name: "route"}),
		bytes: map[string]*Traffic{}, relayed: map[string]*Counter{},
		lost: r.Counter("safepit_gateway_sandboxes_lost_total", "Sandboxes that were marked as lost by this gateway, by reason.", lostReasons),
		errors: r.Counter("safepit_http_errors_total",
			"Error answers of the API by class and by the code in their body: internal for one that has none and is a 5xx, none for a 4xx without one.",
			Label{"class", []string{"4xx", "5xx"}}, Label{Name: "kind"}),
		Nodes: r.Gauge("safepit_gateway_nodes",
			"Nodes by whose they are and how they are, as in the database. silent: no heartbeat for 30 seconds.",
			Label{"of", []string{"installation", "owners"}}, Label{"state", nodeStates}),
		NodesConnected: r.Gauge("safepit_gateway_nodes_connected", "Nodes that this gateway reaches by itself."),
		TunnelsFree:    r.Gauge("safepit_gateway_tunnels_free", "Tunnels of nodes that wait here for a request."),
		TunnelsFreeMin: r.Gauge("safepit_gateway_tunnels_free_min", "Tunnels that wait here of the node that has the fewest."),
		TunnelWaiters:  r.Gauge("safepit_gateway_tunnel_waiters", "Requests that wait here for a tunnel of a node."),
		StoreUp:        r.Gauge("safepit_gateway_store_up", "1 when the last look at the database worked, else 0."),
		Sandboxes:      r.Gauge("safepit_gateway_sandboxes", "Sandboxes in the database by state.", states),
		Queued:         r.Gauge("safepit_gateway_queue_length", "Creates that wait for a place."),
		Webhooks:       r.Gauge("safepit_gateway_webhook_deliveries_pending", "Webhook deliveries that were not made yet."),
		WebhooksLate:   r.Gauge("safepit_gateway_webhook_delay_seconds", "How long ago the oldest webhook delivery was due."),
		HeartbeatAge: r.Gauge("safepit_gateway_heartbeat_age_seconds",
			"Age of the oldest last heartbeat among the nodes of the installation that are not revoked."),
	}
	bytes := r.Counter("safepit_http_bytes_total",
		"Bytes of request and answer bodies, terminals and tunnels, by kind. in: from the client.", Label{"kind", byteKinds}, direction)
	for _, k := range byteKinds {
		g.bytes[k] = &Traffic{In: bytes.With(k, "in"), Out: bytes.With(k, "out")}
	}
	relayed := r.Counter("safepit_gateway_relay_requests_total",
		"Requests between replicas. out: sent to another one, failed: it could not be reached, in: from another one.",
		Label{"result", []string{"out", "failed", "in"}})
	for _, v := range []string{"out", "failed", "in"} {
		g.relayed[v] = relayed.With(v)
	}
	g.relayTook = r.Histogram("safepit_gateway_relay_duration_seconds",
		"How long until the answer to a request through another replica began.", requestBounds).With()
	return g
}

var nodeStates = []string{"ready", "cordoned", "draining", "silent", "revoked", Other}

// Traffic counts bytes in both directions.
type Traffic struct{ In, Out *Counter }

// Bytes is the traffic of a kind.
func (g *Gateway) Bytes(kind string) *Traffic {
	if t := g.bytes[kind]; t != nil {
		return t
	}
	return g.bytes[Other]
}

// Route is what is counted for one route.
type Route struct {
	codes [6]*Counter // by the first digit of the status
	gone  *Counter
	app   *Counter
	took  *Histogram
}

// Route is that of a pattern of the gateway's, never of a path.
func (g *Gateway) Route(pattern string) *Route {
	if r, ok := g.routes.Load(pattern); ok {
		return r.(*Route)
	}
	r := &Route{gone: g.requests.With(pattern, CodeGone), app: g.requests.With(pattern, CodeApp), took: g.durations.With(pattern)}
	r.codes[0] = g.requests.With(pattern, Other)
	for i, c := range codes[:5] {
		r.codes[i+1] = g.requests.With(pattern, c)
	}
	got, _ := g.routes.LoadOrStore(pattern, r)
	return got.(*Route)
}

// Answered counts an answer with this status, which began after d.
func (r *Route) Answered(status int, d time.Duration) {
	i := status / 100
	if i < 0 || i >= len(r.codes) {
		i = 0
	}
	r.codes[i].Inc()
	r.took.Observe(d)
}

// Gone counts a request whose client left.
func (r *Route) Gone() { r.gone.Inc() }

// AppFailed counts an answer 5xx of the app behind a preview.
func (r *Route) AppFailed(d time.Duration) {
	r.app.Inc()
	r.took.Observe(d)
}

// Lost counts a sandbox that was marked as lost.
func (g *Gateway) Lost(reason string) {
	if g != nil {
		g.lost.With(LostReason(reason)).Inc()
	}
}

// RelayedIn counts a request from another replica.
func (g *Gateway) RelayedIn() {
	if g != nil {
		g.relayed["in"].Inc()
	}
}

// RelayedOut counts a request that began to go to another replica at began, once
// that answered or failed.
func (g *Gateway) RelayedOut(began time.Time, err error) {
	if g == nil {
		return
	}
	if err != nil {
		g.relayed["failed"].Inc()
		return
	}
	g.relayed["out"].Inc()
	g.relayTook.Observe(time.Since(began))
}

// ---- Why a sandbox was lost ----

var lostReasons = Label{"reason", []string{"memory_limit", "node_memory", "stopped", "snapshot_unreadable", "hibernation", "wake", "node_restarted", "node_lost", Other}}

// LostReason is the value of the label reason for the words that a runtime, a
// node or the gateway has for it. Their owner reads those, and they may have
// numbers and errors in them.
func LostReason(words string) string {
	for _, r := range []struct{ words, reason string }{
		{"it ran out of memory", "memory_limit"},
		{"its node ran out of memory", "node_memory"},
		{"it stopped by itself", "stopped"},
		{"its memory could not be read", "snapshot_unreadable"},
		{"its disk could not be read", "snapshot_unreadable"},
		{"its hibernation failed", "hibernation"},
		{"its guest may have run", "wake"},
		{"its node was lost while it ran", "node_lost"},
	} {
		if strings.HasPrefix(words, r.words) {
			return r.reason
		}
	}
	if words == "" {
		return "node_restarted"
	}
	return Other
}

// ---- The database ----

// DB is what the store of a gateway counts.
type DB struct {
	took map[string]*Histogram

	Connections, MaxConnections *Gauges
	waits, waited               *Counters
}

// Pools of connections. SQLite has one for writes, of one connection, and one
// for reads; Postgres has one for all.
var pools = Label{"pool", []string{"all", "write", "read"}}

// NewDB adds what a store counts to r.
func NewDB(r *Registry) *DB {
	if r == nil {
		return nil
	}
	d := &DB{
		took:           map[string]*Histogram{},
		Connections:    r.Gauge("safepit_db_connections", "Connections of this gateway to its database.", pools, Label{"state", []string{"used", "idle"}}),
		MaxConnections: r.Gauge("safepit_db_connections_max", "How many connections this gateway may open to its database.", pools),
		waits:          r.Counter("safepit_db_waits_total", "Queries that waited for a connection.", pools),
		waited:         r.Counter("safepit_db_wait_seconds_total", "How long queries waited for a connection. Its rate is how many wait at a time.", pools),
	}
	took := r.Histogram("safepit_db_query_duration_seconds",
		"How long the store took, with the wait for a connection. transaction: all of its queries.", queryBounds, Label{"kind", dbKinds})
	for _, k := range dbKinds {
		d.took[k] = took.With(k)
	}
	return d
}

var dbKinds = []string{"read", "write", "transaction"}

// Took counts a query or a transaction.
func (d *DB) Took(kind string, t time.Duration) { d.took[kind].Observe(t) }

// Pool has the waits of a pool be read from it.
func (d *DB) Pool(pool string, waits, seconds func() float64) {
	d.waits.Read(waits, pool)
	d.waited.Read(seconds, pool)
}

// ---- A store of objects ----

// Objects is what a node counts of its requests to S3.
type Objects struct {
	requests *Counters
	took     *Histograms
	bytes    Traffic
}

var methods = Label{"method", []string{"GET", "HEAD", "PUT", "POST", "DELETE", Other}}

// NewObjects adds what a client of S3 counts to r.
func NewObjects(r *Registry) *Objects {
	if r == nil {
		return nil
	}
	o := &Objects{
		requests: r.Counter("safepit_s3_requests_total", "Requests to the S3 store of the snapshots, each try on its own. failed: there was no answer.",
			methods, Label{"code", []string{"2xx", "3xx", "4xx", "5xx", "failed", Other}}),
		took: r.Histogram("safepit_s3_request_duration_seconds",
			"How long until the answer to a request to S3 began, with the upload of its body.", requestBounds, methods),
	}
	bytes := r.Counter("safepit_s3_bytes_total", "Bytes of bodies. in: downloaded.", direction)
	o.bytes = Traffic{In: bytes.With("in"), Out: bytes.With("out")}
	return o
}

// Transport counts what goes through next.
func (o *Objects) Transport(next http.RoundTripper) http.RoundTripper {
	return &objectTransport{next, o}
}

type objectTransport struct {
	next http.RoundTripper
	o    *Objects
}

func (t *objectTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	began := time.Now()
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		if r.Context().Err() == nil { // else somebody gave it up
			t.o.requests.With(r.Method, "failed").Inc()
		}
		return resp, err
	}
	t.o.took.With(r.Method).Observe(time.Since(began))
	t.o.requests.With(r.Method, string('0'+rune(resp.StatusCode/100))+"xx").Inc()
	t.o.bytes.Out.Add(uint64(max(r.ContentLength, 0)))
	resp.Body = CountBody(resp.Body, t.o.bytes.In)
	return resp, nil
}

// CloseIdleConnections is what http.Client.CloseIdleConnections calls.
func (t *objectTransport) CloseIdleConnections() {
	if c, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// Failed counts an error answer with status and the code of its body, "" for
// none.
func (g *Gateway) Failed(status int, kind string) {
	if g == nil || status < 400 {
		return
	}
	class := "4xx"
	if status >= 500 {
		class = "5xx"
	}
	if kind == "" {
		kind = "none"
		if status >= 500 {
			kind = "internal"
		}
	}
	g.errors.With(class, kind).Inc()
}

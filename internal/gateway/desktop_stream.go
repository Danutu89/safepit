package gateway

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/ws"
)

// Links that show the desktop of a sandbox to somebody without an API key, on
// their own or in an iframe:
//
//	https://6080-<id>.safepit.<domain>/.safepit/stream/<token>/
//
// It is the page of the preview, on the host of the preview, but the token is in
// the path: a browser doesn't send cookies to a frame in another site's page.
// The gateway ends both WebSockets itself. That is how it keeps a viewer from
// using the desktop (rfb.go) and closes what is open when links are revoked.

const (
	streamPath = "/.safepit/stream/"
	// streamKeyLabel keeps this key apart from the others made from the same
	// secret: a preview token is no link, and the other way around.
	streamKeyLabel = "sp desktop stream v1"
	// maxStreamViewers bounds the open connections to one desktop.
	maxStreamViewers = 50
	// maxClientMessage and maxServerMessage bound one WebSocket message.
	maxClientMessage = 1 << 20
	maxServerMessage = 4 << 20
	// peerTimeout bounds what one replica asks of another.
	peerTimeout = 5 * time.Second
)

// streamLink is what a token says: "<key id>.<expiry>.<v or c>.<signature>".
type streamLink struct {
	keyID    string
	expires  int64 // Unix seconds
	viewOnly bool
}

// streamToken signs l for sb. The signature covers the DesktopLinkGen of the
// sandbox, which changes when its links are revoked.
func (s *Server) streamToken(sb store.Sandbox, l streamLink) string {
	mode := "c"
	if l.viewOnly {
		mode = "v"
	}
	said := l.keyID + "." + strconv.FormatInt(l.expires, 10) + "." + mode
	mac := hmac.New(sha256.New, []byte(s.streamKey))
	mac.Write([]byte(sb.ID + ":" + strconv.FormatInt(sb.DesktopLinkGen, 10) + ":" + said))
	return said + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// One answer for every link that doesn't work: it doesn't tell which sandboxes
// exist.
var errStreamLink = &apiError{code: http.StatusUnauthorized, msg: "this link has expired or was revoked"}

// openStream returns the sandbox and the link that token opens now: signed by
// this gateway for this sandbox, not expired or revoked, and made with an API
// key that still works.
func (s *Server) openStream(ctx context.Context, id, token string) (store.Sandbox, streamLink, error) {
	fail := func(err error) (store.Sandbox, streamLink, error) {
		if errors.Is(err, store.ErrNotFound) {
			return store.Sandbox{}, streamLink{}, errStreamLink
		}
		return store.Sandbox{}, streamLink{}, s.storeErr(err)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 4 {
		return fail(store.ErrNotFound)
	}
	expires, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return fail(store.ErrNotFound)
	}
	l := streamLink{keyID: parts[0], expires: expires, viewOnly: parts[2] != "c"}
	sb, err := s.cfg.Store.GetSandbox(ctx, id)
	if err != nil {
		return fail(err)
	}
	if !hmac.Equal([]byte(token), []byte(s.streamToken(sb, l))) || time.Now().Unix() >= l.expires || sb.State == proto.StateLost {
		return fail(store.ErrNotFound)
	}
	if err := s.linkWorks(ctx, l.keyID); err != nil {
		return fail(err)
	}
	if err := ownerAsleep(sb); err != nil {
		return store.Sandbox{}, streamLink{}, err
	}
	return sb, l, nil
}

// handleDesktopStream makes a link.
func (s *Server) handleDesktopStream(w http.ResponseWriter, r *http.Request) {
	var req proto.DesktopStreamRequest
	if err := decodeBody(r, &req); err != nil {
		s.writeErr(w, r, err)
		return
	}
	c := callerOf(r)
	sb, err := s.ownSandbox(r.Context(), c, r.PathValue("id"))
	ttl := cmp.Or(req.TTLSec, proto.DefaultDesktopStreamTTL)
	switch {
	case err != nil:
	case sb.State == proto.StateLost:
		err = lostError(sb)
	case ttl < proto.MinDesktopStreamTTL || ttl > proto.MaxDesktopStreamTTL:
		err = &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf("ttl_sec must be from %d to %d", proto.MinDesktopStreamTTL, proto.MaxDesktopStreamTTL)}
	case sb.PreviewAuth != "token":
		// Its address is in the link: whoever has that could just open the
		// preview, use the desktop, and go on after the link is revoked.
		err = &apiError{code: http.StatusConflict, msg: "the previews of this sandbox are public, so a link to its desktop would limit nothing; create it with preview_auth \"token\""}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	l := streamLink{keyID: c.linkID(), expires: time.Now().Unix() + int64(ttl), viewOnly: req.ViewOnly == nil || *req.ViewOnly}
	if sb.ExpiresAt != nil {
		l.expires = min(l.expires, sb.ExpiresAt.Unix())
	}
	u := s.PreviewURL(sb.ID, proto.DesktopPort) + strings.TrimPrefix(streamPath, "/") + s.streamToken(sb, l) + "/"
	if l.viewOnly {
		// For the page only: it hides what the gateway doesn't let through.
		u += "?view_only=1&resize=scale"
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, proto.DesktopStream{URL: u, ExpiresAt: time.Unix(l.expires, 0).UTC(), ViewOnly: l.viewOnly})
}

// handleRevokeStream ends every link to the desktop of a sandbox, and the
// connections opened with them.
func (s *Server) handleRevokeStream(w http.ResponseWriter, r *http.Request) {
	sb, err := s.ownSandbox(r.Context(), callerOf(r), r.PathValue("id"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if err := s.cfg.Store.RevokeDesktopLinks(r.Context(), sb.ID); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			err = s.storeErr(err)
		}
		s.writeErr(w, r, err)
		return
	}
	s.viewers.close(sb.ID)
	s.closePeerViewers(context.WithoutCancel(r.Context()), sb.ID)
	w.WriteHeader(http.StatusNoContent)
}

// ---- the page and its WebSocket ----

// serveStream answers a request below streamPath on the preview host of the
// desktop of sandbox id.
func (s *Server) serveStream(w http.ResponseWriter, r *http.Request, id string) {
	token, path, slash := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), streamPath), "/")
	// From here on nothing sees the token: not the sandbox, not the log.
	r = withoutPreviewAuth(r)
	r.Header.Del("Referer")
	r.URL.RawPath = "/" + path
	var err error
	if r.URL.Path, err = url.PathUnescape(r.URL.RawPath); err != nil {
		s.writeErr(w, r, &apiError{code: http.StatusBadRequest, msg: "bad path"})
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")

	socket := ws.Requested(r)
	var v *viewer
	if socket {
		// Known before the link is checked: a link revoked in between either
		// fails the check or finds the viewer to close.
		v = s.viewers.add(id)
		defer s.viewers.remove(id, v)
	}
	sb, link, err := s.openStream(r.Context(), id, token)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if !slash { // the page names its files relative to its own address
		to := streamPath + token + "/"
		if r.URL.RawQuery != "" {
			to += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, to, http.StatusFound)
		return
	}
	if sb, err = s.moveOver(r.Context(), sb); err != nil {
		s.writeErr(w, r, err)
		return
	}
	nc, err := s.resolveNode(r.Context(), sb.NodeID)
	if err != nil {
		s.writeErr(w, r, &apiError{code: http.StatusServiceUnavailable, msg: "node not connected"})
		return
	}
	s.returned(r.Context(), nc, sb)
	if err := s.linkAwake(r.Context(), nc, sb, s.guarded(r.Context(), nc, sb)); err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.current(r.Context(), nc, sb)
	r, done := s.cuttable(r, sb.OwnerID)
	defer done()
	switch {
	case socket && r.URL.Path != "/websockify":
		s.writeErr(w, r, &apiError{code: http.StatusNotFound, msg: "the WebSocket of a desktop is at websockify"})
	case socket:
		s.serveViewer(w, r, nc, sb, link, v, token)
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		w.Header().Set("Allow", "GET, HEAD")
		s.writeErr(w, r, &apiError{code: http.StatusMethodNotAllowed, msg: "a link to a desktop only shows it"})
	default:
		// No other way to a connection of its own, around the filter.
		r.Header.Del("Connection")
		r.Header.Del("Upgrade")
		s.proxyEdited(w, r, nc, previewPath(sb.ID, proto.DesktopPort, "/"), http.Header{proto.HeaderPreviewPath: {r.URL.EscapedPath()}},
			func(resp *http.Response) error {
				// The page of the preview may not be framed by other sites; this
				// one is for that, and has no cookie another site could use.
				resp.Header.Del("X-Frame-Options")
				resp.Header.Set("Content-Security-Policy", "frame-ancestors *")
				resp.Header.Set("Referrer-Policy", "no-referrer")
				return nil
			})
	}
}

// serveViewer connects a browser to the desktop until one of them leaves, the
// link expires, or the link is revoked.
func (s *Server) serveViewer(w http.ResponseWriter, r *http.Request, nc *nodeConn, sb store.Sandbox, link streamLink, v *viewer, token string) {
	if s.viewers.count(sb.ID) > maxStreamViewers {
		s.writeErr(w, r, &apiError{code: http.StatusTooManyRequests, msg: "too many viewers of this desktop", retryAfter: 10})
		return
	}
	own, err := s.ownerOf(r.Context(), sb.OwnerID)
	done := func() {}
	if err == nil {
		done, err = s.use(r.Context(), own, nc, sb)
	}
	if err != nil {
		s.writeErr(w, r, forLink(err))
		return
	}
	defer done()
	base, err := url.Parse(nc.base)
	if err != nil {
		s.writeErr(w, r, &apiError{code: http.StatusBadGateway, msg: "node " + nc.id + " has an unusable url; re-register it"})
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	desk, err := ws.Dial(ctx, nc.upgradeTransport(), nc.base+previewPath(sb.ID, proto.DesktopPort, "/websockify"), http.Header{
		proto.HeaderNodeToken:   {nc.getToken()},
		proto.HeaderPreviewPath: {"/websockify"},
		"Origin":                {"http://" + base.Host}, // the desktop wants its own page, by the host it is called with
	}, maxServerMessage)
	if err != nil {
		s.writeErr(w, r, desktopDialErr(nc, err))
		return
	}
	defer desk.Close(ws.CloseNormal, "")
	c, err := ws.Accept(w, r, maxClientMessage)
	if err != nil {
		return // answered
	}
	defer c.Close(ws.CloseNormal, "")
	defer s.conns.add(sb.OwnerID, func() {
		c.Close(ws.ClosePolicy, "the sandbox was suspended")
		desk.Close(ws.CloseNormal, "")
	})()
	go c.KeepAlive(ptyPing)

	end := func(why string) { c.Close(ws.ClosePolicy, why) } // ends both sides, see the reader below
	go func() {
		expired := time.NewTimer(time.Until(time.Unix(link.expires, 0)))
		defer expired.Stop()
		check := time.NewTicker(s.cfg.TunnelKeyCheck)
		defer check.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-v.closed:
				end("the link was revoked")
				return
			case <-expired.C:
				end("the link has expired")
				return
			case <-check.C:
				// What nobody tells this replica: the API key was revoked, or
				// the replica that revoked the links didn't get through.
				cctx, done := context.WithTimeout(ctx, 10*time.Second)
				_, _, err := s.openStream(cctx, sb.ID, token)
				done()
				if errors.Is(err, errStreamLink) {
					end("the link was revoked")
					return
				}
			}
		}
	}()
	go func() {
		// Whatever ends the client's side ends the connection to the desktop.
		defer desk.Close(ws.CloseNormal, "")
		filter := viewFilter{}
		for {
			b, text, err := c.Read()
			if err != nil {
				return
			}
			if text {
				c.Close(ws.CloseProtocol, "a desktop takes binary messages only")
				return
			}
			if link.viewOnly {
				out, err := filter.pass(b)
				if err != nil {
					c.Close(ws.ClosePolicy, err.Error())
					return
				}
				if b = out; len(b) == 0 {
					continue
				}
			}
			if desk.Write(b) != nil {
				return
			}
		}
	}()
	for {
		b, _, err := desk.Read()
		if err != nil {
			var bye *ws.CloseError
			if errors.As(err, &bye) && bye.Code == ws.CloseNormal {
				c.Close(ws.CloseNormal, bye.Reason) // "idle"
			} else {
				c.Close(ws.CloseInternal, "the connection to the desktop was lost")
			}
			return
		}
		if c.Write(b) != nil {
			return
		}
	}
}

// desktopDialErr is why there is no connection to the desktop.
func desktopDialErr(nc *nodeConn, err error) error {
	var se *ws.StatusError
	if !errors.As(err, &se) {
		return nc.unreachable(err)
	}
	defer se.Response.Body.Close()
	if se.Response.StatusCode == http.StatusUnauthorized {
		return nc.unreachable(errNodeRefused)
	}
	var e proto.Error
	b, _ := io.ReadAll(io.LimitReader(se.Response.Body, 64<<10))
	if json.Unmarshal(b, &e) != nil || e.Error == "" {
		e.Error = "the desktop refused the connection"
	}
	return &apiError{code: http.StatusBadGateway, msg: e.Error}
}

// ---- who is watching ----

// viewer is one open connection to a desktop.
type viewer struct{ closed chan struct{} }

// viewers are the connections open on this replica, by sandbox.
type viewers struct {
	mu sync.Mutex
	m  map[string]map[*viewer]struct{}
}

func (vs *viewers) add(id string) *viewer {
	v := &viewer{closed: make(chan struct{})}
	vs.mu.Lock()
	defer vs.mu.Unlock()
	if vs.m == nil {
		vs.m = map[string]map[*viewer]struct{}{}
	}
	if vs.m[id] == nil {
		vs.m[id] = map[*viewer]struct{}{}
	}
	vs.m[id][v] = struct{}{}
	return v
}

func (vs *viewers) remove(id string, v *viewer) {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	delete(vs.m[id], v)
	if len(vs.m[id]) == 0 {
		delete(vs.m, id)
	}
}

func (vs *viewers) count(id string) int {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	return len(vs.m[id])
}

// close tells every viewer of a sandbox to go.
func (vs *viewers) close(id string) {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	for v := range vs.m[id] {
		close(v.closed)
	}
	delete(vs.m, id)
}

// peerViewers is where a replica takes the word of another that the links of a
// sandbox were revoked, on its relay.
const peerViewers = "/viewers/close/"

// closePeerViewers closes the viewers of a sandbox on the other replicas. One
// that can't be told finds out at its next check.
func (s *Server) closePeerViewers(ctx context.Context, id string) {
	if !s.ha {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()
	peers, err := s.replicaStore.ListReplicas(ctx, time.Now().UTC().Add(-replicaTTL))
	if err != nil {
		s.log.WarnContext(ctx, "ha: viewers of a desktop on other replicas not closed", "sandbox", id, "err", err)
		return
	}
	var wg sync.WaitGroup
	for _, p := range peers {
		if p.ID == s.replicaID || p.InternalAddr == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, err := s.tellReplica(ctx, p, http.MethodPost, peerViewers+url.PathEscape(id))
			if err == nil {
				if code == http.StatusNoContent {
					return
				}
				err = fmt.Errorf("status %d", code)
			}
			s.log.WarnContext(ctx, "ha: viewers of a desktop on another replica not closed", "sandbox", id, "replica", p.ID, "err", err)
		}()
	}
	wg.Wait()
}

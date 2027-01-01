package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/ws"
)

// Tokens that a page in a browser opens one terminal or one file with, without the
// service whose page it is in between: docs/design/BROWSER-TOKEN.md. The service
// asks for one over the admin API, and says there when a person is out.
//
// The routes are those of API keys. A request with such a token goes through
// fromBrowser instead of authed, and then on to the same handler.

const (
	// browserTokenTTL is for the way from the service to the page and back.
	browserTokenTTL = 30 * time.Second
	// browserMost is how long a terminal may stay open. It bounds the rows that a
	// gateway leaves behind when it crashes.
	browserMost = 7 * 24 * time.Hour
	// browserPrune is how often the rows that have expired are deleted.
	browserPrune = time.Hour
	// maxBrowserPath bounds the path in a request for a token.
	maxBrowserPath = 4096
	badPerson      = "person must be 1 to 128 letters, digits, '.', '_', ':', '@' and '-', beginning with a letter or a digit"
	// preflightAge is how long a browser may remember what it may send.
	preflightAge = "600"
)

var browserToken = regexp.MustCompile(fmt.Sprintf(`^%s(?:%s_)?[0-9a-f]{%d}$`, proto.BrowserTokenPrefix, regionPattern, 2*tokenBytes))

// There is one answer for every token that doesn't open what was asked for.
var errBrowserToken = &apiError{code: http.StatusUnauthorized, msg: "this browser token was used, has expired, was taken back, or is for something else"}

// ParseBrowserOrigins reads --browser-origins: the origins, separated by commas, as
// browsers send them.
func ParseBrowserOrigins(list string) ([]string, error) {
	var out []string
	for raw := range strings.SplitSeq(list, ",") {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		bad := func(why string) error { return fmt.Errorf("--browser-origins %q: %s", raw, why) }
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.Opaque != "" || u.User != nil || strings.TrimSuffix(raw, "/") != u.Scheme+"://"+u.Host {
			return nil, bad("must be an origin, such as https://app.example.com")
		}
		host, port := strings.ToLower(u.Hostname()), u.Port()
		if strings.ContainsFunc(host, func(r rune) bool { return r <= ' ' || r > '~' || r == '*' }) {
			return nil, bad("must name one host, in ASCII and without wildcards")
		}
		ip := net.ParseIP(host)
		// Whoever is on the way could put a script of their own into a page without TLS.
		if local := host == "localhost" || ip != nil && ip.IsLoopback(); u.Scheme != "https" && !(u.Scheme == "http" && local) {
			return nil, bad("must be https, except for localhost")
		}
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		if port != "" && !(u.Scheme == "https" && port == "443") && !(u.Scheme == "http" && port == "80") {
			host += ":" + port
		}
		if o := u.Scheme + "://" + host; !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out, nil
}

// ---- the admin API ----

func (s *Server) handleAdminBrowserToken(w http.ResponseWriter, r *http.Request, owner string) {
	var req proto.BrowserTokenRequest
	err := decodeBody(r, &req)
	if err == nil {
		err = checkBrowserToken(req)
	}
	if err == nil && len(s.cfg.BrowserOrigins) == 0 {
		err = &apiError{code: http.StatusNotImplemented, msg: "this server takes no browsers: start it with --browser-origins"}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	own, err := s.ownerOf(r.Context(), owner)
	if err == nil && own != nil && own.Suspension != nil {
		err = suspendedErr(own.Suspension)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	admin := callerOf(r).admin
	sb, err := s.ownSandbox(r.Context(), caller{owner: owner, admin: admin}, req.SandboxID)
	if err == nil && sb.State == proto.StateLost {
		err = lostError(sb)
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	token := NewToken(proto.BrowserTokenPrefix, s.cfg.Region)
	expires := time.Now().Add(browserTokenTTL).UTC().Truncate(time.Second)
	if err := s.cfg.Store.AddBrowserToken(r.Context(), store.BrowserToken{Hash: store.HashKey(token), OwnerID: owner, Person: req.Person,
		SandboxID: sb.ID, Action: req.Action, Path: req.Path, AdminID: admin, ExpiresAt: expires}); err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, proto.BrowserToken{Token: token, URL: s.browserURL(sb.ID, req), ExpiresAt: expires})
}

func checkBrowserToken(req proto.BrowserTokenRequest) error {
	file := req.Action == proto.BrowserReadFile || req.Action == proto.BrowserWriteFile
	switch {
	case req.SandboxID == "":
		return badBody("sandbox_id is missing")
	case !ownerID.MatchString(req.Person): // it has to fit in the path that takes the token back
		return badBody(badPerson)
	case !file && req.Action != proto.BrowserTerminal:
		return badBody("action must be %s, %s or %s", proto.BrowserTerminal, proto.BrowserReadFile, proto.BrowserWriteFile)
	case !file && req.Path != "":
		return badBody("path is only for a file")
	case file && (req.Path == "" || len(req.Path) > maxBrowserPath || !storableText(req.Path)):
		return badBody("path must be that of the file, at most %d bytes of text", maxBrowserPath)
	}
	return nil
}

// browserURL is where the page goes with its token.
func (s *Server) browserURL(id string, req proto.BrowserTokenRequest) string {
	base := strings.TrimSuffix(s.cfg.PublicURL, "/")
	if req.Action != proto.BrowserTerminal {
		return base + "/v1/sandboxes/" + id + "/files?" + url.Values{"path": {req.Path}}.Encode()
	}
	if rest, ok := strings.CutPrefix(base, "http"); ok { // https too
		base = "ws" + rest
	}
	return base + "/v1/sandboxes/" + id + "/pty"
}

// handleAdminEndBrowser takes back all that a person has of an owner. What is open
// on another gateway is closed at its next look.
func (s *Server) handleAdminEndBrowser(w http.ResponseWriter, r *http.Request, owner string) {
	person := r.PathValue("person")
	if !ownerID.MatchString(person) {
		s.writeErr(w, r, badBody(badPerson))
		return
	}
	if err := s.cfg.Store.DeleteBrowserTokensOf(r.Context(), owner, person); err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	select {
	case s.browsers.kick <- struct{}{}:
	default:
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- the page ----

// orBrowser is authed for h that a page may open too, with a token for action.
func (s *Server) orBrowser(action string, h http.HandlerFunc) http.Handler {
	keyed := s.authed(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := browserTokenOf(r, action)
		if token == "" || len(s.cfg.BrowserOrigins) == 0 || callerOf(r).admin != "" {
			keyed.ServeHTTP(w, r)
			return
		}
		s.fromBrowser(w, r, action, token, h)
	})
}

// browserTokenOf is the token in r, "" if it has none. For a terminal it is one of
// the subprotocols, the only thing that a page can add to a WebSocket besides the
// URL, which others log.
func browserTokenOf(r *http.Request, action string) string {
	if action != proto.BrowserTerminal {
		if key := requestKey(r); strings.HasPrefix(key, proto.BrowserTokenPrefix) {
			return key
		}
		return ""
	}
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for p := range strings.SplitSeq(v, ",") {
			if p = strings.TrimSpace(p); strings.HasPrefix(p, proto.BrowserTokenPrefix) {
				return p
			}
		}
	}
	return ""
}

// fromBrowser has h answer a request of a page, if its token is for that.
func (s *Server) fromBrowser(w http.ResponseWriter, r *http.Request, action, token string, h http.HandlerFunc) {
	if !s.fromOurPage(w, r) {
		return
	}
	if action == proto.BrowserTerminal && !ws.Requested(r) {
		w.Header().Set("Upgrade", "websocket")
		s.writeErr(w, r, &apiError{code: http.StatusUpgradeRequired, msg: "this endpoint is a WebSocket"})
		return
	}
	if !browserToken.MatchString(token) {
		s.writeErr(w, r, errBrowserToken)
		return
	}
	now := time.Now().UTC()
	t, err := s.cfg.Store.UseBrowserToken(r.Context(), store.HashKey(token), now, now.Add(browserMost))
	if errors.Is(err, store.ErrNotFound) {
		s.writeErr(w, r, s.notHere(token, "browser token", errBrowserToken))
		return
	}
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	// From here on it is spent, whatever comes of it.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	b := &browserSession{hash: t.Hash, admin: t.AdminID, cancel: cancel}
	defer s.forgetBrowser(r.Context(), b)
	defer s.browsers.add(b)()

	q := url.Values{}
	if t.Path != "" {
		q.Set("path", t.Path)
	}
	c := caller{owner: t.OwnerID, admin: t.AdminID, tokenID: t.AdminID, actor: t.Person, client: clientOf(r.UserAgent())}
	switch err = s.linkWorks(ctx, t.AdminID); {
	case errors.Is(err, store.ErrNotFound), err == nil && (t.SandboxID != r.PathValue("id") || t.Action != action || r.URL.Query().Encode() != q.Encode()):
		err = errBrowserToken
	case err != nil:
		err = s.storeErr(err)
	default:
		if c.own, err = s.ownerOf(ctx, t.OwnerID); err == nil && c.suspension() != nil {
			err = suspendedErr(c.suspension())
		}
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	identify(ctx, c)
	// What a browser adds is for the gateway alone.
	r = r.Clone(context.WithValue(context.WithValue(ctx, callerKey, c), browserKey{}, b))
	r.URL.RawQuery = q.Encode()
	for _, name := range []string{"Authorization", "X-API-Key", "Sec-WebSocket-Protocol", "Origin", "Referer", "Cookie"} {
		r.Header.Del(name)
	}
	if action == proto.BrowserTerminal {
		// A browser drops a connection that doesn't name one of those it asked for.
		w.Header().Set("Sec-WebSocket-Protocol", proto.BrowserTerminalProtocol)
	} else {
		r.Header.Del("Connection") // no other way to a connection of its own
		r.Header.Del("Upgrade")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
	}
	h(w, r)
}

// fromOurPage lets a request in that a page of one of the origins made, whose
// scripts may read the answer then. It answers any other.
func (s *Server) fromOurPage(w http.ResponseWriter, r *http.Request) bool {
	h := w.Header()
	h.Add("Vary", "Origin")
	o := r.Header.Values("Origin")
	if len(o) != 1 || !slices.Contains(s.cfg.BrowserOrigins, o[0]) {
		s.writeErr(w, r, &apiError{code: http.StatusForbidden, msg: "pages of this origin may not use browser tokens; --browser-origins lists those that may"})
		return false
	}
	h.Set("Access-Control-Allow-Origin", o[0])
	h.Set("Access-Control-Expose-Headers", "Retry-After")
	return true
}

// preflight answers a browser that asks whether a page may send a request for a
// file. It reports false for any other request.
func (s *Server) preflight(w http.ResponseWriter, r *http.Request) bool {
	method := r.Header.Get("Access-Control-Request-Method")
	if r.Method != http.MethodOptions || len(s.cfg.BrowserOrigins) == 0 || method != http.MethodGet && method != http.MethodPut {
		return false
	}
	if _, pattern := s.mux.Handler(&http.Request{Method: method, URL: r.URL, Host: r.Host}); pattern != method+" /v1/sandboxes/{id}/files" {
		return false
	}
	if s.fromOurPage(w, r) {
		w.Header().Set("Access-Control-Allow-Methods", "GET, PUT")
		// Traceparent and Tracestate: the page's own trace goes on here.
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Traceparent, Tracestate")
		w.Header().Set("Access-Control-Max-Age", preflightAge)
		w.WriteHeader(http.StatusNoContent)
	}
	return true
}

// ---- what is open ----

type browserKey struct{}

// browserSession is what one token opened.
type browserSession struct {
	hash, admin string
	cancel      context.CancelFunc

	mu    sync.Mutex
	why   string // it was ended
	close func(why string)
}

// browserOf is the session that r is of, nil for any other request.
func browserOf(r *http.Request) *browserSession {
	b, _ := r.Context().Value(browserKey{}).(*browserSession)
	return b
}

// atEnd has f called when the session is ended from outside, also if it was
// already. Without it only its context ends, which a WebSocket outlives.
func (b *browserSession) atEnd(f func(why string)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.close = f; b.why != "" {
		go f(b.why)
	}
}

func (b *browserSession) end(why string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.why != "" {
		return
	}
	b.why = why
	if f := b.close; f != nil {
		go func() { // closing may wait for the other side
			defer b.cancel()
			f(why)
		}()
		return
	}
	b.cancel()
}

// fileAnswer edits the answer with a file for a page: nil for any other request.
// It comes from the sandbox, which could otherwise set cookies for the origin of
// the gateway, send the page elsewhere, or open the answer to other pages.
func (b *browserSession) fileAnswer() func(*http.Response) error {
	if b == nil {
		return nil
	}
	return func(resp *http.Response) error {
		for name := range resp.Header {
			switch name {
			case "Content-Type", "Content-Length", "Content-Range":
			default:
				resp.Header.Del(name)
			}
		}
		return nil
	}
}

// browserSessions are those of this gateway.
type browserSessions struct {
	kick chan struct{} // look now

	mu sync.Mutex
	m  map[*browserSession]bool
}

func (bs *browserSessions) add(b *browserSession) (done func()) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if bs.m == nil {
		bs.m = map[*browserSession]bool{}
	}
	bs.m[b] = true
	return func() {
		bs.mu.Lock()
		defer bs.mu.Unlock()
		delete(bs.m, b)
	}
}

func (bs *browserSessions) all() []*browserSession {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	out := make([]*browserSession, 0, len(bs.m))
	for b := range bs.m {
		out = append(out, b)
	}
	return out
}

// forgetBrowser deletes the row of a session that is over.
func (s *Server) forgetBrowser(ctx context.Context, b *browserSession) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.cfg.Store.DeleteBrowserToken(ctx, b.hash); err != nil {
		s.log.WarnContext(ctx, "a used browser token stays in the store until it expires", "err", err)
	}
}

// browserLoop ends what was opened with tokens that are gone. It looks in the
// store, so it doesn't matter which gateway took them back, nor whether that one
// reaches this one. A gateway that drains still does it.
func (s *Server) browserLoop() {
	t := time.NewTicker(s.cfg.OwnerCheck)
	defer t.Stop()
	var pruned time.Time
	for {
		select {
		case <-s.baseCtx.Done():
			return
		case <-t.C:
		case <-s.browsers.kick:
		}
		ctx, cancel := context.WithTimeout(s.baseCtx, s.cfg.OwnerCheck+5*time.Second)
		err := s.checkBrowsers(ctx)
		if err != nil && s.baseCtx.Err() == nil {
			s.log.WarnContext(ctx, "what browsers have open can't be checked", "err", err)
		}
		if now := time.Now().UTC(); err == nil && now.Sub(pruned) >= browserPrune {
			if err := s.cfg.Store.PruneBrowserTokens(ctx, now); err == nil {
				pruned = now
			} else if s.baseCtx.Err() == nil {
				s.log.WarnContext(ctx, "expired browser tokens are still there", "err", err)
			}
		}
		cancel()
	}
}

// checkBrowsers ends the sessions whose row, or admin token, is gone. A store that
// doesn't answer ends none: that is not a removal.
func (s *Server) checkBrowsers(ctx context.Context) error {
	open := s.browsers.all()
	if len(open) == 0 {
		return nil
	}
	hashes, admins := make([]string, len(open)), map[string]bool{}
	for i, b := range open {
		hashes[i], admins[b.admin] = b.hash, true
	}
	live, err := s.cfg.Store.LiveBrowserTokens(ctx, hashes, time.Now().UTC())
	if err != nil {
		return err
	}
	for id := range admins {
		err := s.linkWorks(ctx, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		admins[id] = err == nil
	}
	there := map[string]bool{}
	for _, h := range live {
		there[h] = true
	}
	for _, b := range open {
		if !there[b.hash] || !admins[b.admin] {
			b.end("access to this sandbox was taken back")
		}
	}
	return nil
}

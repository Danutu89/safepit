package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"hash/maphash"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Danutu89/safepit/internal/store"
)

const previewCookieName = "safepit_preview"

// previewToken is "<key id>.<HMAC-SHA256(preview secret, sandbox id + port +
// key id), base64url>". It lives as long as the API key that asked for it.
func (s *Server) previewToken(id string, port int, keyID string) string {
	mac := hmac.New(sha256.New, []byte(s.previewSecret))
	mac.Write([]byte(id + ":" + strconv.Itoa(port) + ":" + keyID))
	return keyID + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// validPreviewToken reports whether tok opens the preview now: signed by this
// gateway, for an API key (or a token made with one) that is not revoked.
func (s *Server) validPreviewToken(ctx context.Context, id string, port int, tok string) (bool, error) {
	keyID, _, _ := strings.Cut(tok, ".")
	if !hmac.Equal([]byte(tok), []byte(s.previewToken(id, port, keyID))) {
		return false, nil
	}
	err := s.linkWorks(ctx, keyID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// checkPreviewPort refuses the port of SSH. sshd takes an HTTP request for a
// failed login and for a while refuses the address it came from, which in a
// sandbox is everybody's: 127.0.0.1. Whoever has the URL of a public preview
// could keep all of SSH out.
func checkPreviewPort(port int) error {
	if port == 22 {
		return &apiError{code: http.StatusBadRequest, msg: "port 22 is for SSH and has no preview; use: sp tunnel ID 22"}
	}
	return nil
}

// previewURLFor returns the preview URL, with ?safepit_token= when the sandbox
// requires token-authenticated previews. r is the request that asks for it.
func (s *Server) previewURLFor(r *http.Request, sb store.Sandbox, port int) string {
	u := s.PreviewURL(sb.ID, port)
	if sb.PreviewAuth == "token" {
		u += "?safepit_token=" + s.previewToken(sb.ID, port, callerOf(r).tokenID)
	}
	return u
}

func (s *Server) previewCookie(r *http.Request, token string) *http.Cookie {
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	return &http.Cookie{
		Name:     previewCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	}
}

// previewGate enforces preview auth. It returns true when the request may be
// forwarded. For a valid ?safepit_token= it sets the host cookie and redirects
// to the URL without the token (returning false).
func (s *Server) previewGate(w http.ResponseWriter, r *http.Request, sb store.Sandbox, port int) bool {
	if sb.PreviewAuth != "token" {
		return true
	}
	if tok := r.URL.Query().Get("safepit_token"); tok != "" {
		ok, err := s.validPreviewToken(r.Context(), sb.ID, port, tok)
		if err != nil {
			s.writeErr(w, r, s.storeErr(err))
			return false
		}
		if !ok {
			s.writeErr(w, r, &apiError{code: http.StatusUnauthorized, msg: "invalid preview token"})
			return false
		}
		http.SetCookie(w, s.previewCookie(r, tok))
		q := r.URL.Query()
		q.Del("safepit_token")
		target := *r.URL
		target.RawQuery = q.Encode()
		// A path starting with "//" would send the browser to another host.
		http.Redirect(w, r, "/"+strings.TrimLeft(target.RequestURI(), "/"), http.StatusFound)
		return false
	}
	ok := false
	if ck, err := r.Cookie(previewCookieName); err == nil {
		if ok, err = s.validPreviewToken(r.Context(), sb.ID, port, ck.Value); err != nil {
			s.writeErr(w, r, s.storeErr(err))
			return false
		}
	}
	if !ok {
		s.writeErr(w, r, &apiError{code: http.StatusUnauthorized, msg: "preview token required"})
		return false
	}
	if !s.fromOwnPage(r, sb.ID) {
		s.writeErr(w, r, &apiError{code: http.StatusForbidden, msg: "requests from other sites are not allowed"})
		return false
	}
	return true
}

// fromOwnPage reports whether no page outside the previews of sandbox id made r.
// All previews are one site to a browser: SameSite doesn't stop the page of one
// sandbox from using the cookie of another, nor CORS from opening a WebSocket.
func (s *Server) fromOwnPage(r *http.Request, id string) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) > 1 {
		return false
	}
	if origins[0] == "null" { // also what an own form sends under no-referrer
		return r.Header.Get("Sec-Fetch-Site") == "same-origin"
	}
	u, err := url.Parse(origins[0])
	if err != nil || u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	_, from, ok := s.parsePreviewHost(u.Host)
	return ok && strings.EqualFold(from, id)
}

var browserSeed = maphash.MakeSeed()

// manyAtOnce reports whether a browser made r over HTTP/2. It asks for a hundred
// files of a page at once then, instead of six. Other clients choose how many
// they send, as over HTTP/1.1, and a proxy in front speaks for many browsers.
func manyAtOnce(r *http.Request) bool {
	return r.ProtoMajor != 1 && r.Header.Get("Sec-Fetch-Mode") != "" && r.Header.Get("X-Forwarded-For") == ""
}

// withoutPreviewAuth returns r without the preview token (cookie and query):
// whoever holds it can open the preview, so the app must not see it.
// Everything else is left as the client sent it.
func withoutPreviewAuth(r *http.Request) *http.Request {
	r = r.Clone(r.Context())
	var cookies []string
	for _, line := range r.Header["Cookie"] {
		if line = dropPairs(line, ";", previewCookieName); line != "" {
			cookies = append(cookies, line)
		}
	}
	if cookies == nil {
		r.Header.Del("Cookie")
	} else {
		r.Header["Cookie"] = cookies
	}
	r.URL.RawQuery = dropPairs(r.URL.RawQuery, "&", "safepit_token")
	return r
}

// dropPairs removes the name=value pairs called name from a list.
func dropPairs(list, sep, name string) string {
	pairs := strings.Split(list, sep)
	kept := slices.DeleteFunc(pairs, func(p string) bool {
		k, _, _ := strings.Cut(p, "=")
		if sep == "&" { // a query name may be escaped: safepit%5Ftoken
			if plain, err := url.QueryUnescape(k); err == nil {
				k = plain
			}
		}
		return strings.TrimSpace(k) == name
	})
	return strings.TrimSpace(strings.Join(kept, sep))
}

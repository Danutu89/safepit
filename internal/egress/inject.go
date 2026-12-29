package egress

import (
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
)

// authHeaders are the usual names of headers that say who makes a request,
// spelled as normalHeader does.
var authHeaders = []string{
	"authorization", "x-authorization", "x-api-key", "x-apikey", "api-key", "apikey", "x-goog-api-key",
	"x-goog-iam-authorization-token", "x-auth-token", "x-access-token", "private-token", "job-token", "deploy-token",
}

// authParams are the query parameters that do the same. googleAuthParams do it
// at Google; elsewhere "key" is an ordinary name.
var (
	authParams       = []string{"api_key", "apikey", "api-key", "access_token"}
	googleAuthParams = []string{"key", "oauth_token"}
)

// credentialsFor returns the credentials of the policy that belong to host.
func credentialsFor(pol *proto.EgressPolicy, host string) []proto.Credential {
	var out []proto.Credential
	for _, c := range pol.Credentials {
		if Allowed([]string{c.Domain}, host) {
			out = append(out, c)
		}
	}
	return out
}

// allows reports whether pol lets the sandbox reach host.
func allows(pol *proto.EgressPolicy, host string) bool {
	return Allowed(pol.AllowDomains, host) || slices.ContainsFunc(pol.Credentials, func(c proto.Credential) bool {
		return c.Allow && Allowed([]string{c.Domain}, host)
	})
}

// inject sets the credentials of the request's host and returns them. What the
// sandbox sent to authenticate itself there is removed first: with a key of
// somebody else, an allowed host is a way out for data. A request to a host
// without credentials is left alone, and one with OnlySent is for requests that
// came with its header. ok is false when r would carry in clear
// text a credential that does not allow it.
func inject(pol *proto.EgressPolicy, r *http.Request) (used []proto.Credential, ok bool) {
	used = credentialsFor(pol, r.URL.Hostname())
	if len(used) == 0 {
		return nil, true
	}
	if r.URL.Scheme != "https" && slices.ContainsFunc(used, func(c proto.Credential) bool { return !c.AllowHTTP }) {
		return nil, false
	}
	sent := func(c proto.Credential) bool {
		for k := range r.Header {
			if normalHeader(k) == normalHeader(c.Header) {
				return true
			}
		}
		return false
	}
	set := slices.DeleteFunc(slices.Clone(used), func(c proto.Credential) bool { return c.OnlySent && !sent(c) })
	stripAuth(r, used)
	// The answer is searched for the values: it has to come whole and readable.
	r.Header.Del("Range")
	r.Header.Del("If-Range")
	r.Header.Set("Accept-Encoding", "identity")
	for _, c := range set {
		r.Header.Set(c.Header, c.Value)
	}
	return set, true
}

func stripAuth(r *http.Request, used []proto.Credential) {
	names := slices.Clone(authHeaders)
	params := slices.Clone(authParams)
	google := Allowed([]string{"*.googleapis.com"}, r.URL.Hostname())
	for _, c := range used {
		names = append(names, normalHeader(c.Header))
		google = google || normalHeader(c.Header) == "x-goog-api-key"
	}
	if google {
		params = append(params, googleAuthParams...)
	}
	for k := range r.Header {
		if slices.Contains(names, normalHeader(k)) {
			delete(r.Header, k)
		}
	}
	r.Trailer = nil
	u := *r.URL
	u.User = nil // net/http makes an Authorization header of it
	u.RawQuery = stripParams(u.RawQuery, params)
	r.URL = &u
}

// normalHeader is the spelling header names are compared in. Many servers
// take "_" for "-".
func normalHeader(name string) string {
	return strings.ReplaceAll(strings.ToLower(name), "_", "-")
}

// stripParams removes the named parameters from a raw query and leaves the
// others as they were written. Some servers split at ";" too, so a part that
// has one of the names after a ";" goes as well.
func stripParams(raw string, names []string) string {
	named := func(part string) bool {
		k, _, _ := strings.Cut(part, "=")
		if s, err := url.QueryUnescape(k); err == nil {
			k = s
		}
		// Google also takes its parameters with a "$" in front.
		return slices.Contains(names, strings.TrimPrefix(strings.ToLower(strings.TrimSpace(k)), "$"))
	}
	parts := strings.Split(raw, "&")
	kept := slices.DeleteFunc(parts, func(p string) bool { return slices.ContainsFunc(strings.Split(p, ";"), named) })
	return strings.Join(kept, "&")
}

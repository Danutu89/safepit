// Package client is a small Go client for the public sandbox HTTP API.
//
// It uses only the standard library, returns typed API errors with the HTTP
// status and the server's message, honours Retry-After on 429 with a bounded
// number of retries, and never forwards the API key on a redirect to another
// host. The key is never included in error messages.
package client

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
)

const (
	// DefaultBaseURL is used when no gateway URL is configured.
	DefaultBaseURL = "http://localhost:8080"
	// MaxFileSize is the server's per-file limit for the file API.
	MaxFileSize = 64 << 20
	// MaxExecRequestBytes is the server's limit on the size of an exec
	// request JSON body (stdin, argv and env share it).
	MaxExecRequestBytes = 1 << 20
	// DefaultMaxRetries is the default number of 429 retries.
	DefaultMaxRetries = 2
	// DefaultMaxRetryWait caps a single wait between retries.
	DefaultMaxRetryWait = 30 * time.Second
	// DefaultParallel is how many requests at once a client keeps connections for.
	DefaultParallel = 16
	// maxRedirects is the same bound net/http uses by default.
	maxRedirects = 10
	// maxEventBytes bounds one event of a stream, twice the longest line the
	// guest-agent's own events may have.
	maxEventBytes = 32 << 20
	// maxErrorBody bounds what is kept of an error answer.
	maxErrorBody = 64 << 10
	// maxAnswerBytes bounds a JSON answer. The largest is an exec result: 8 MiB
	// for each of stdout and stderr, up to six times that once escaped.
	maxAnswerBytes = 128 << 20
)

// Config configures a Client.
type Config struct {
	// BaseURL is the gateway URL, e.g. http://localhost:8080.
	BaseURL string
	// APIKey is sent as Authorization: Bearer on every request.
	APIKey string
	// UserAgent names the program, for whoever looks at who used the key.
	UserAgent string
	// HTTPClient is optional; when nil a default client is built. Its
	// redirect policy is wrapped so the key is dropped on cross-host
	// redirects.
	HTTPClient *http.Client
	// Parallel is how many requests at once HTTPClient is good for; Client.Parallel
	// returns it. 0 uses DefaultParallel.
	Parallel int
	// MaxRetries is the number of retries after a 429 response. 0 uses
	// DefaultMaxRetries; negative disables retries.
	MaxRetries int
	// MaxRetryWait is the longest single wait honoured between retries. If
	// Retry-After asks for more, the 429 is returned instead of retrying
	// early. 0 uses DefaultMaxRetryWait.
	MaxRetryWait time.Duration
}

// APIError is a non-2xx response from the API.
type APIError struct {
	StatusCode int
	Message    string
	// RetryAfter is set on 429 when the server sent a valid Retry-After.
	RetryAfter time.Duration
	// Code tells apart errors with the same status; "" from an older gateway.
	Code string
	// Retryable: the same request may work later, and can't do anything twice.
	Retryable bool
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("http %d", e.StatusCode)
	}
	return fmt.Sprintf("http %d: %s", e.StatusCode, e.Message)
}

// TooLargeError reports a request that exceeds a documented fixed server
// limit and is refused locally before anything is sent.
type TooLargeError struct {
	What  string // "file" or "exec request"
	Size  int64
	Limit int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("%s is too large: %d bytes, limit is %d bytes", e.What, e.Size, e.Limit)
}

// Client speaks the public REST API.
type Client struct {
	baseURL      string
	apiKey       string
	userAgent    string
	hc           *http.Client
	parallel     int
	maxRetries   int
	maxRetryWait time.Duration
	// sleep waits between retries; tests replace it.
	sleep func(ctx context.Context, d time.Duration) error
}

// WithUserAgent is c under another name.
func (c *Client) WithUserAgent(ua string) *Client {
	named := *c
	named.userAgent = ua
	return &named
}

// New builds a client.
func New(cfg Config) (*Client, error) {
	base, err := NormalizeURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{}
	if cfg.HTTPClient != nil {
		copied := *cfg.HTTPClient
		hc = &copied
	} else if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		// It keeps two idle connections to a server: of more requests at once, each
		// would end by closing its own.
		tr = tr.Clone()
		tr.MaxIdleConnsPerHost = DefaultParallel
		hc.Transport = tr
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	prevCheck := hc.CheckRedirect
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		sameGateway := isSameGateway(baseURL, req.URL)
		if first := via[0].Method; first != http.MethodGet && first != http.MethodHead {
			// net/http replays a write as GET on 301, 302 and 303: following it
			// would report a delete as done although nothing was deleted.
			if req.Method != first {
				return fmt.Errorf("the gateway answered %s with a redirect to %s, which was not followed; use that address as the gateway URL", first, req.URL.Redacted())
			}
			// 307 and 308 replay the body, which may hold files or env values.
			if !sameGateway {
				return fmt.Errorf("the gateway answered %s with a redirect to another host, %s, which was not followed", first, req.URL.Redacted())
			}
		}
		// Never send the API key anywhere but to the configured gateway.
		if !sameGateway {
			req.Header.Del("Authorization")
			req.Header.Del("X-API-Key")
		}
		if prevCheck != nil {
			return prevCheck(req, via)
		}
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		return nil
	}
	maxRetries := cfg.MaxRetries
	if maxRetries == 0 {
		maxRetries = DefaultMaxRetries
	}
	maxWait := cfg.MaxRetryWait
	if maxWait == 0 {
		maxWait = DefaultMaxRetryWait
	}
	c := &Client{
		baseURL:      base,
		apiKey:       cfg.APIKey,
		userAgent:    cfg.UserAgent,
		hc:           hc,
		parallel:     cmp.Or(cfg.Parallel, DefaultParallel),
		maxRetries:   maxRetries,
		maxRetryWait: maxWait,
	}
	c.sleep = sleepCtx
	return c, nil
}

// Parallel is how many requests at once the client's connections are good for.
func (c *Client) Parallel() int { return c.parallel }

// isSameGateway reports whether u is on the configured gateway. Moving from
// http to https on the same host counts, a downgrade to http does not.
func isSameGateway(base, u *url.URL) bool {
	return strings.EqualFold(u.Host, base.Host) && (u.Scheme == base.Scheme || u.Scheme == "https")
}

// NormalizeURL validates a gateway URL and removes a trailing slash.
func NormalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = DefaultBaseURL
	}
	raw = withScheme(raw)
	u, err := url.Parse(raw)
	if err != nil {
		if strings.Contains(raw, "@") {
			// The cause quotes pieces of the URL, maybe of the password.
			return "", fmt.Errorf("invalid URL %q", shownURL(raw))
		}
		return "", fmt.Errorf("invalid URL %q: %v", shownURL(raw), errors.Unwrap(err))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("invalid URL %q: scheme must be http or https", shownURL(raw))
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid URL %q: missing host", shownURL(raw))
	}
	if u.User != nil {
		return "", fmt.Errorf("invalid URL %q: credentials are not allowed in the URL", shownURL(raw))
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid URL %q: query and fragment are not allowed", shownURL(raw))
	}
	// The escaped forms: a decoded %3F in the path or %25 in an IPv6 zone would
	// make another address.
	host := (&url.URL{Scheme: u.Scheme, Host: strings.Map(lowerASCII, u.Host)}).String()
	if _, err := url.Parse(host); err != nil {
		// url.Parse takes a raw IPv6 zone that it does not take back escaped.
		return "", fmt.Errorf("invalid URL %q: invalid host", shownURL(raw))
	}
	return host + strings.TrimRight(u.EscapedPath(), "/"), nil
}

// lowerASCII leaves other letters to IDNA: lower-casing some of them gives
// another name.
func lowerASCII(r rune) rune {
	if 'A' <= r && r <= 'Z' {
		r += 'a' - 'A'
	}
	return r
}

// withScheme adds the http:// that a URL given as host:port leaves out. A "://"
// further on belongs to the path or the query.
func withScheme(raw string) string {
	if scheme, _, ok := strings.Cut(raw, "://"); !ok || strings.ContainsAny(scheme, ":/?#@") {
		return "http://" + raw
	}
	return raw
}

// shownURL is raw as it may appear in an error: without what comes before the
// host (credentials) and without the query and fragment. It works on the text
// because raw may not parse.
func shownURL(raw string) string {
	scheme, rest, _ := strings.Cut(raw, "://")
	if i := strings.LastIndex(rest, "@"); i >= 0 {
		rest = "***@" + rest[i+1:]
	}
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	return scheme + "://" + rest
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) endpoint(path string, q url.Values) string {
	u := c.baseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (c *Client) newRequest(ctx context.Context, method, path string, q url.Values, body []byte, contentType, accept string) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint(path, q), r)
	if err != nil {
		return nil, err
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return req, nil
}

func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if strings.Trim(v, "0123456789") == "" {
		secs, err := strconv.ParseInt(v, 10, 32)
		if err != nil {
			// More than fits is a very long wait, not a missing header.
			secs = math.MaxInt32
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

// send performs a request, retrying 429 responses a bounded number of times.
// Request bodies are byte slices so they can be replayed safely: a 429 is
// produced by the auth/rate-limit layer before the handler runs.
func (c *Client) send(ctx context.Context, method, path string, q url.Values, body []byte, contentType, accept string) (*http.Response, error) {
	for _, seg := range strings.Split(path, "/")[1:] {
		// Only a sandbox id can give these. Cleaned by the server, the path
		// would name another resource.
		if seg == "" || seg == "." || seg == ".." {
			return nil, fmt.Errorf("invalid sandbox id %q", seg)
		}
	}
	attempts := c.maxRetries + 1
	if c.maxRetries < 0 {
		attempts = 1
	}
	for attempt := 0; attempt < attempts; attempt++ {
		req, err := c.newRequest(ctx, method, path, q, body, contentType, accept)
		if err != nil {
			return nil, err
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("%s %s: %w", method, path, ctx.Err())
			}
			return nil, fmt.Errorf("%s %s: %w", method, path, c.hideKey(err))
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter, hasRetryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			if attempt+1 < attempts {
				wait := retryAfter
				if !hasRetryAfter {
					wait = 200 * time.Millisecond << uint(attempt)
					if wait > c.maxRetryWait {
						wait = c.maxRetryWait
					}
				}
				if wait <= c.maxRetryWait {
					io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
					resp.Body.Close()
					if err := c.sleep(ctx, wait); err != nil {
						return nil, fmt.Errorf("%s %s: %w", method, path, err)
					}
					continue
				}
				// Retry-After is longer than we are willing to wait: return the
				// 429 for the caller to handle instead of retrying early.
			}
			return nil, decodeAPIError(resp, retryAfter, c.apiKey)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, decodeAPIError(resp, 0, c.apiKey)
		}
		return resp, nil
	}
	return nil, errors.New("rate limit retries exhausted")
}

// hideKey keeps the API key out of err: a server that repeats it, in a body or
// in the address of a redirect, gets it quoted by the errors of the decoders.
func (c *Client) hideKey(err error) error {
	if err == nil || c.apiKey == "" || !strings.Contains(err.Error(), c.apiKey) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), c.apiKey, "[redacted]"))
}

func decodeAPIError(resp *http.Response, retryAfter time.Duration, key string) *APIError {
	defer resp.Body.Close()
	// Longer than what is kept by one key: a key at the cut stays whole, to be
	// redacted. The cut comes first, since redacting moves the text after it.
	b, _ := io.ReadAll(io.LimitReader(resp.Body, int64(maxErrorBody+len(key))))
	cut := maxErrorBody
	if key != "" {
		cut = max(cut, bytes.LastIndex(b[:min(len(b), maxErrorBody+len(key)-1)], []byte(key))+len(key))
	}
	hide := func(s string) string {
		if key == "" {
			return s
		}
		return strings.ReplaceAll(s, key, "[redacted]")
	}
	text := hide(string(b[:min(len(b), cut)]))
	msg := strings.TrimSpace(text)
	d, ok := proto.ParseError([]byte(text))
	if ok {
		msg = hide(d.Message)
		if d.URL != "" { // where to do something about it
			msg += " (" + hide(d.URL) + ")"
		}
	}
	return &APIError{StatusCode: resp.StatusCode, Message: msg, RetryAfter: retryAfter, Code: hide(d.Code), Retryable: d.Retryable}
}

func (c *Client) doJSON(ctx context.Context, method, path string, q url.Values, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		body, err = json.Marshal(in)
		if err != nil {
			return err
		}
	}
	contentType := ""
	if body != nil {
		contentType = "application/json"
	}
	resp, err := c.send(ctx, method, path, q, body, contentType, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	return c.hideKey(decodeAnswer(resp.Body, out))
}

// decodeAnswer reads exactly one JSON value.
func decodeAnswer(r io.Reader, out any) error {
	b, err := io.ReadAll(io.LimitReader(r, maxAnswerBytes+1))
	if err != nil {
		return err
	}
	if len(b) > maxAnswerBytes {
		return fmt.Errorf("the gateway's answer is too large: the limit is %d bytes", maxAnswerBytes)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("the gateway's answer is not the expected JSON: %w", err)
	}
	return nil
}

// checkSandbox refuses an answer that names no sandbox.
func checkSandbox(sb proto.Sandbox, err error) (proto.Sandbox, error) {
	if err == nil && sb.ID == "" {
		err = errors.New("the gateway's answer has no sandbox id")
	}
	return sb, err
}

func sandboxPath(id string) string {
	return "/v1/sandboxes/" + url.PathEscape(id)
}

// CreateSandbox creates a sandbox.
func (c *Client) CreateSandbox(ctx context.Context, req proto.CreateSandboxRequest) (proto.Sandbox, error) {
	var sb proto.Sandbox
	if err := cmp.Or(
		checkText("the template", req.Template),
		checkText("the snapshot", req.Snapshot),
		checkTextMap("the environment", req.Env),
		checkTextMap("the metadata", req.Metadata),
	); err != nil {
		return sb, err
	}
	if req.Egress != nil {
		if err := checkEgress(req.Egress.AllowDomains, req.Egress.UpgradeHTTPS, req.Egress.Credentials); err != nil {
			return sb, err
		}
	}
	err := c.doJSON(ctx, http.MethodPost, "/v1/sandboxes", nil, req, &sb)
	return checkSandbox(sb, err)
}

// ListSandboxes lists the caller's sandboxes.
func (c *Client) ListSandboxes(ctx context.Context) ([]proto.Sandbox, error) {
	var list []proto.Sandbox
	err := c.doJSON(ctx, http.MethodGet, "/v1/sandboxes", nil, nil, &list)
	if list == nil {
		list = []proto.Sandbox{}
	}
	return list, err
}

// ListSandboxPage lists up to limit of the caller's sandboxes, the oldest first,
// from where cursor says ("" = the first). next is the cursor of the page after
// it, "" when there is none. A gateway without pages answers with all of them.
func (c *Client) ListSandboxPage(ctx context.Context, limit int, cursor string) (list []proto.Sandbox, next string, err error) {
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	resp, err := c.send(ctx, http.MethodGet, "/v1/sandboxes", q, nil, "", "")
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	err = c.hideKey(decodeAnswer(resp.Body, &list))
	return list, resp.Header.Get(proto.HeaderNextCursor), err
}

// ListSecrets lists the secrets a policy of the caller can name, without their
// values.
func (c *Client) ListSecrets(ctx context.Context) ([]proto.SecretInfo, error) {
	var list []proto.SecretInfo
	err := c.doJSON(ctx, http.MethodGet, "/v1/secrets", nil, nil, &list)
	if list == nil {
		list = []proto.SecretInfo{}
	}
	return list, err
}

// GetSandbox fetches one sandbox.
func (c *Client) GetSandbox(ctx context.Context, id string) (proto.Sandbox, error) {
	var sb proto.Sandbox
	err := c.doJSON(ctx, http.MethodGet, sandboxPath(id), nil, nil, &sb)
	return checkSandbox(sb, err)
}

// RebuildSandbox starts to give a sandbox the system that its template has now.
// Sandbox.Rebuild of GetSandbox tells how it goes.
func (c *Client) RebuildSandbox(ctx context.Context, id string, req proto.RebuildRequest) (proto.Sandbox, error) {
	var sb proto.Sandbox
	err := c.doJSON(ctx, http.MethodPost, sandboxPath(id)+"/rebuild", nil, req, &sb)
	return checkSandbox(sb, err)
}

// Wake asks for a paused or hibernated sandbox to start waking, and returns
// before it is awake. It is not activity: without a call after it, the sandbox
// pauses again after its usual idle time.
func (c *Client) Wake(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodPost, sandboxPath(id)+"/wake", nil, nil, nil)
}

// DeleteSandbox destroys a sandbox.
func (c *Client) DeleteSandbox(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, sandboxPath(id), nil, nil, nil)
}

// GetEgress fetches the egress policy of a sandbox. The values of its
// credentials are never given back.
func (c *Client) GetEgress(ctx context.Context, id string) (proto.EgressInfo, error) {
	return c.egress(ctx, http.MethodGet, id, nil)
}

// SetEgress replaces the whole egress policy of a sandbox: a field left out
// takes its default, credentials included.
func (c *Client) SetEgress(ctx context.Context, id string, p proto.EgressPolicy) error {
	if err := checkEgress(p.AllowDomains, p.UpgradeHTTPS, p.Credentials); err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodPut, sandboxPath(id)+"/egress", nil, p, nil)
}

// PatchEgress changes the fields of p that are not nil and keeps the others. It
// returns the policy as it is after the change.
func (c *Client) PatchEgress(ctx context.Context, id string, p proto.EgressPatch) (proto.EgressInfo, error) {
	// A pointer to a nil slice would be sent as null, which changes nothing.
	p.AllowDomains, p.UpgradeHTTPS, p.Credentials = notNull(p.AllowDomains), notNull(p.UpgradeHTTPS), notNull(p.Credentials)
	if err := checkEgress(deref(p.AllowDomains), deref(p.UpgradeHTTPS), deref(p.Credentials)); err != nil {
		return proto.EgressInfo{}, err
	}
	return c.egress(ctx, http.MethodPatch, id, p)
}

func (c *Client) egress(ctx context.Context, method, id string, in any) (proto.EgressInfo, error) {
	var out *proto.EgressInfo
	if err := c.doJSON(ctx, method, sandboxPath(id)+"/egress", nil, in, &out); err != nil {
		return proto.EgressInfo{}, err
	}
	if out == nil || out.AllowDomains == nil {
		// Read as "no domains", it would hide that the policy is not known.
		return proto.EgressInfo{}, errors.New("the gateway's answer has no egress policy")
	}
	return *out, nil
}

func notNull[T any](list *[]T) *[]T {
	if list != nil && *list == nil {
		return &[]T{}
	}
	return list
}

func deref[T any](list *[]T) []T {
	if list == nil {
		return nil
	}
	return *list
}

func checkEgress(allow, upgrade []string, creds []proto.Credential) error {
	if err := cmp.Or(checkText("the egress policy", allow...), checkText("the egress policy", upgrade...)); err != nil {
		return err
	}
	for _, c := range creds {
		if err := checkText("an egress credential", c.Domain, c.Header, c.Value, c.Secret); err != nil {
			return err
		}
	}
	return nil
}

// PreviewURL asks for the public preview URL of a port inside a sandbox.
func (c *Client) PreviewURL(ctx context.Context, id string, port int) (string, error) {
	if port <= 0 || port > 65535 {
		return "", fmt.Errorf("invalid port %d", port)
	}
	var out struct {
		URL string `json:"url"`
	}
	err := c.doJSON(ctx, http.MethodGet, sandboxPath(id)+"/preview/"+strconv.Itoa(port), nil, nil, &out)
	return out.URL, err
}

// checkText refuses text JSON cannot carry: encoding/json would replace the
// bytes that are not UTF-8 and another command would run. The value stays out of
// the error, it may be a secret.
func checkText(what string, texts ...string) error {
	for _, s := range texts {
		if !utf8.ValidString(s) {
			return fmt.Errorf("%s is not valid UTF-8 text", what)
		}
	}
	return nil
}

func checkTextMap(what string, m map[string]string) error {
	for k, v := range m {
		if err := checkText(what, k, v); err != nil {
			return err
		}
	}
	return nil
}

func marshalExec(req proto.ExecRequest) ([]byte, error) {
	if err := cmp.Or(
		checkText("the command", append([]string{req.Shell}, req.Cmd...)...),
		checkText("the working directory", req.Cwd),
		checkTextMap("the environment", req.Env),
		checkText("stdin", req.Stdin),
	); err != nil {
		return nil, err
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxExecRequestBytes {
		return nil, &TooLargeError{What: "exec request", Size: int64(len(b)), Limit: MaxExecRequestBytes}
	}
	return b, nil
}

// Exec runs a command and waits for it (JSON mode, output capped by the
// server at 8 MiB per stream).
func (c *Client) Exec(ctx context.Context, id string, req proto.ExecRequest) (proto.ExecResult, error) {
	var res proto.ExecResult
	body, err := marshalExec(req)
	if err != nil {
		return res, err
	}
	resp, err := c.send(ctx, http.MethodPost, sandboxPath(id)+"/exec", nil, body, "application/json", "")
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	answer := struct {
		*proto.ExecResult
		ExitCode *int `json:"exit_code"`
	}{ExecResult: &res}
	if err := decodeAnswer(resp.Body, &answer); err != nil {
		return res, c.hideKey(err)
	}
	if answer.ExitCode == nil {
		// Reading it as 0 would report a success nobody saw.
		return res, errors.New("the gateway's answer has no exit code")
	}
	res.ExitCode = *answer.ExitCode
	return res, nil
}

// ExecStream runs a command over SSE, calling fn for every event, and
// returns the exit code of the final "exit" event.
func (c *Client) ExecStream(ctx context.Context, id string, req proto.ExecRequest, fn func(proto.ExecEvent)) (int, error) {
	body, err := marshalExec(req)
	if err != nil {
		return -1, err
	}
	resp, err := c.send(ctx, http.MethodPost, sandboxPath(id)+"/exec", nil, body, "application/json", "text/event-stream")
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	exitCode := -1
	seenExit := false
	err = readSSE(resp.Body, func(ev proto.ExecEvent) bool {
		if ev.Type == "exit" {
			exitCode = ev.ExitCode
			seenExit = true
		}
		if fn != nil {
			fn(ev)
		}
		// The exit event is the last one: do not wait for the connection.
		return !seenExit
	})
	if err != nil {
		return exitCode, c.hideKey(err)
	}
	if !seenExit {
		return -1, errors.New("exec stream ended without an exit event")
	}
	return exitCode, nil
}

// ReadSSE parses a stream of exec events. Lines may arrive split across any
// number of reads. An event the stream ends in the middle of is dropped; one
// larger than 32 MiB is an error.
func ReadSSE(r io.Reader, fn func(proto.ExecEvent)) error {
	return readSSE(r, func(ev proto.ExecEvent) bool {
		if fn != nil {
			fn(ev)
		}
		return true
	})
}

var (
	// errStopSSE ends readSSE early without an error.
	errStopSSE       = errors.New("stop")
	errEventTooLarge = fmt.Errorf("sse: event too large: the limit is %d bytes", maxEventBytes)
)

// readSSE is ReadSSE that stops when fn returns false.
func readSSE(r io.Reader, fn func(proto.ExecEvent) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	// A read error is reported once: keep it until the bytes before it are used.
	bom, readErr := br.Peek(3)
	if string(bom) == "\ufeff" {
		br.Discard(3)
	}
	var event string
	// line is the line being read; data holds the event's data lines, each
	// followed by a newline.
	var line, data []byte
	dispatch := func() error {
		name := event
		event = ""
		if len(data) == 0 {
			return nil
		}
		ev, err := decodeExecEvent(name, data)
		if err != nil {
			return err
		}
		data = data[:0]
		if !fn(ev) {
			return errStopSSE
		}
		return nil
	}
	endLine := func() error {
		if len(line) == 0 {
			return dispatch()
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			event = string(value)
		case "data":
			data = append(append(data, value...), '\n')
		default:
			// A comment (no field name) or an unknown field (id:, retry:).
		}
		line = line[:0]
		return nil
	}
	// A line ends with \n, \r or \r\n. A \r ends it at once: waiting for the
	// next byte would hold back an event that is already complete.
	afterCR := false
	for {
		if br.Buffered() == 0 {
			if readErr == nil {
				_, readErr = br.Peek(1)
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			} else if readErr != nil {
				return readErr
			}
		}
		chunk, _ := br.Peek(br.Buffered())
		// The next \n and \r at or after i, len(chunk) if there is none.
		lf, cr := -1, -1
		for i := 0; i < len(chunk); {
			if afterCR {
				afterCR = false
				if chunk[i] == '\n' {
					i++
					continue
				}
			}
			if lf < i {
				lf = indexFrom(chunk, i, '\n')
			}
			if cr < i {
				cr = indexFrom(chunk, i, '\r')
			}
			end := min(lf, cr)
			if len(line)+end-i+len(data) > maxEventBytes {
				return errEventTooLarge
			}
			line = append(line, chunk[i:end]...)
			i = end + 1
			if end == len(chunk) {
				break
			}
			afterCR = chunk[end] == '\r'
			if err := endLine(); err == errStopSSE {
				return nil
			} else if err != nil {
				return err
			}
		}
		br.Discard(len(chunk))
	}
}

// indexFrom returns the index of the first c in b at or after i, or len(b).
func indexFrom(b []byte, i int, c byte) int {
	if n := bytes.IndexByte(b[i:], c); n >= 0 {
		return i + n
	}
	return len(b)
}

// decodeExecEvent reads one event's data, a JSON object. The type falls back
// to the SSE event name.
func decodeExecEvent(name string, data []byte) (proto.ExecEvent, error) {
	var ev proto.ExecEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return ev, fmt.Errorf("sse: invalid event data: %w", err)
	}
	if bytes.TrimLeft(data, " \t\r\n")[0] != '{' {
		// null leaves ev empty without an error.
		return ev, errors.New("sse: invalid event data: not an object")
	}
	if ev.Type == "" {
		ev.Type = name
	}
	switch ev.Type {
	case "stdout", "stderr", "error", "exit":
		return ev, nil
	}
	return ev, errors.New("sse: unknown exec event type")
}

// ReadFile downloads a file's bytes.
func (c *Client) ReadFile(ctx context.Context, id, path string) ([]byte, error) {
	f, err := c.OpenFile(ctx, id, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	return data, nil
}

// OpenFile downloads a file as it is read. Past MaxFileSize a read fails.
func (c *Client) OpenFile(ctx context.Context, id, path string) (io.ReadCloser, error) {
	resp, err := c.send(ctx, http.MethodGet, sandboxPath(id)+"/files", url.Values{"path": {path}}, nil, "", "")
	if err != nil {
		return nil, err
	}
	return &openFile{ReadCloser: resp.Body}, nil
}

type openFile struct {
	io.ReadCloser
	size int64
}

func (f *openFile) Read(p []byte) (int, error) {
	n, err := f.ReadCloser.Read(p)
	if f.size += int64(n); f.size > MaxFileSize {
		return 0, &TooLargeError{What: "file", Size: MaxFileSize + 1, Limit: MaxFileSize}
	}
	return n, err
}

// WriteFile uploads a file. A zero mode lets the server use its default.
func (c *Client) WriteFile(ctx context.Context, id, path string, data []byte, mode os.FileMode) error {
	if len(data) > MaxFileSize {
		return &TooLargeError{What: "file", Size: int64(len(data)), Limit: MaxFileSize}
	}
	q := url.Values{"path": {path}}
	if mode != 0 {
		q.Set("mode", strconv.FormatUint(uint64(mode.Perm()), 8))
	}
	resp, err := c.send(ctx, http.MethodPut, sandboxPath(id)+"/files", q, data, "application/octet-stream", "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}

// ListFiles lists a directory inside a sandbox.
func (c *Client) ListFiles(ctx context.Context, id, path string) ([]proto.FileEntry, error) {
	var out []proto.FileEntry
	err := c.doJSON(ctx, http.MethodGet, sandboxPath(id)+"/files/list", url.Values{"path": {path}}, nil, &out)
	if out == nil {
		out = []proto.FileEntry{}
	}
	return out, err
}

// ListTree is ListFiles that may also have, as Entries, what is in the
// directories below. A server that doesn't know that answers like ListFiles.
func (c *Client) ListTree(ctx context.Context, id, path string) ([]proto.TreeEntry, error) {
	var out []proto.TreeEntry
	err := c.doJSON(ctx, http.MethodGet, sandboxPath(id)+"/files/list", url.Values{"path": {path}, "tree": {"1"}}, nil, &out)
	return out, err
}

// ReadArchive asks for small files in one answer: a tar with those of paths, in
// that order, that ends before the first that can't be read or is larger than
// proto.ArchiveFileSize. A server that has no archives answers 404.
func (c *Client) ReadArchive(ctx context.Context, id string, paths []string) (io.ReadCloser, error) {
	body, err := json.Marshal(proto.ArchiveRequest{Paths: paths})
	if err != nil {
		return nil, err
	}
	resp, err := c.send(ctx, http.MethodPost, sandboxPath(id)+"/files/archive", nil, body, "application/json", "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// WriteArchive writes the n files of a tar, each like WriteFile does, up to the
// first error. A server that has no archives answers 404.
func (c *Client) WriteArchive(ctx context.Context, id string, archive []byte, n int) error {
	resp, err := c.send(ctx, http.MethodPut, sandboxPath(id)+"/files/archive", nil, archive, "application/x-tar", "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var got proto.ArchiveWritten
	if err := c.hideKey(decodeAnswer(resp.Body, &got)); err != nil {
		return err
	}
	if got.Files != n {
		return fmt.Errorf("the server wrote %d of %d files", got.Files, n)
	}
	return nil
}

// DeleteFile removes a file or directory tree inside a sandbox.
func (c *Client) DeleteFile(ctx context.Context, id, path string) error {
	return c.doJSON(ctx, http.MethodDelete, sandboxPath(id)+"/files", url.Values{"path": {path}}, nil, nil)
}

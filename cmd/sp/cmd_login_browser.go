package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// `sp login` with a browser: the device flow of RFC 8628, with the service that
// the server names in GET /.well-known/safepit. The service makes the API key
// when the person agrees there; see docs/ADMIN-API.md.

const (
	deviceGrant    = "urn:ietf:params:oauth:grant-type:device_code"
	deviceClientID = "sp"
	// maxLoginAnswer bounds an answer of the service.
	maxLoginAnswer = 1 << 20
	maxLoginWait   = time.Hour
)

// loginSecond is the unit of the times that the service names.
var loginSecond = time.Second

// deviceLogin is one login with the service issuer.
type deviceLogin struct {
	issuer string
	hc     *http.Client
	open   func(url string) error // nil: only say the address
}

func newDeviceLogin(issuer string, open func(string) error) *deviceLogin {
	return &deviceLogin{issuer: issuer, open: open, hc: &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// loginMetadata is what the CLI needs of RFC 8414.
type loginMetadata struct {
	Issuer         string `json:"issuer"`
	DeviceEndpoint string `json:"device_authorization_endpoint"`
	TokenEndpoint  string `json:"token_endpoint"`
}

type deviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	Complete        string `json:"verification_uri_complete"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

type tokenAnswer struct {
	AccessToken  string          `json:"access_token"`
	TokenType    string          `json:"token_type"`
	ExpiresIn    json.RawMessage `json:"expires_in"`
	RefreshToken json.RawMessage `json:"refresh_token"`
}

type loginError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

// run returns the API key that the person agreed to.
func (d *deviceLogin) run(ctx context.Context) (string, error) {
	meta, err := d.metadata(ctx)
	if err != nil {
		return "", err
	}
	code, err := d.code(ctx, meta.DeviceEndpoint)
	if err != nil {
		return "", err
	}
	at := code.VerificationURI
	if code.Complete != "" {
		at = code.Complete
	}
	fmt.Fprintf(cliErr, "To log in, open %s\nand check that it shows this code: %s\n", sanitizeCell(at), sanitizeCell(code.UserCode))
	if d.open != nil {
		if err := d.open(at); err != nil {
			fmt.Fprintln(cliErr, "(no browser could be opened here; use any other, also on another device)")
		}
	}
	fmt.Fprintln(cliErr, "Waiting for you to agree there...")
	return d.poll(ctx, meta.TokenEndpoint, code)
}

// metadataURL puts the well-known part between the host and the path of the
// issuer, as RFC 8414 says.
func metadataURL(issuer string) (string, error) {
	u, err := url.Parse(issuer)
	if err != nil {
		return "", err
	}
	return u.Scheme + "://" + u.Host + "/.well-known/oauth-authorization-server" + strings.TrimSuffix(u.EscapedPath(), "/"), nil
}

func (d *deviceLogin) metadata(ctx context.Context) (loginMetadata, error) {
	var m loginMetadata
	if err := proto.CheckLoginURL(d.issuer); err != nil {
		return m, fmt.Errorf("the server says to log in at %s: %w", d.issuer, err)
	}
	at, err := metadataURL(d.issuer)
	if err != nil {
		return m, err
	}
	status, body, err := d.send(ctx, http.MethodGet, at, nil)
	if err != nil {
		return m, err
	}
	if status != http.StatusOK || json.Unmarshal(body, &m) != nil {
		return m, fmt.Errorf("%s doesn't say how to log in (HTTP %d)", at, status)
	}
	if m.Issuer != d.issuer {
		return m, fmt.Errorf("the server says to log in at %s, but that is %q", d.issuer, m.Issuer)
	}
	for name, e := range map[string]string{"device_authorization_endpoint": m.DeviceEndpoint, "token_endpoint": m.TokenEndpoint} {
		if err := proto.CheckLoginURL(e); err != nil {
			return m, fmt.Errorf("%s of %s: %w", name, d.issuer, err)
		}
	}
	return m, nil
}

func (d *deviceLogin) code(ctx context.Context, endpoint string) (deviceCode, error) {
	var c deviceCode
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown"
	}
	status, body, err := d.send(ctx, http.MethodPost, endpoint, url.Values{"client_id": {deviceClientID}, "device_name": {host}})
	if err != nil {
		return c, err
	}
	if status != http.StatusOK {
		return c, refusedLogin(status, body)
	}
	if json.Unmarshal(body, &c) != nil || c.DeviceCode == "" || c.UserCode == "" || c.ExpiresIn <= 0 {
		return c, errors.New("the service gave no code to log in with")
	}
	for _, at := range []string{c.VerificationURI, c.Complete} {
		if err := proto.CheckLoginURL(at); err != nil && (at != "" || c.VerificationURI == "") {
			return c, fmt.Errorf("the page to log in at: %w", err)
		}
	}
	return c, nil
}

// poll asks for the key until there is an answer to the person's.
func (d *deviceLogin) poll(ctx context.Context, endpoint string, c deviceCode) (string, error) {
	wait := 5 * loginSecond
	if c.Interval > 0 {
		wait = time.Duration(min(c.Interval, 300)) * loginSecond
	}
	ctx, cancel := context.WithTimeout(ctx, min(time.Duration(min(c.ExpiresIn, 86400))*loginSecond, maxLoginWait))
	defer cancel()
	late := errors.New("nobody agreed in time; run sp login again")
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return "", late
			}
			return "", ctx.Err()
		case <-time.After(wait):
		}
		status, body, err := d.send(ctx, http.MethodPost, endpoint, url.Values{
			"grant_type": {deviceGrant}, "device_code": {c.DeviceCode}, "client_id": {deviceClientID},
		})
		if err != nil || status >= 500 {
			// It may be back before the code expires (RFC 8628, section 3.5).
			wait = min(2*wait, 60*loginSecond)
			continue
		}
		if status == http.StatusOK {
			return loginKey(body)
		}
		var e loginError
		_ = json.Unmarshal(body, &e)
		switch e.Code {
		case "authorization_pending":
		case "slow_down":
			wait += 5 * loginSecond
		case "access_denied":
			return "", errors.New("the login was refused in the browser")
		case "expired_token":
			return "", late
		default:
			return "", refusedLogin(status, body)
		}
	}
}

// loginKey reads the API key. One that has to be renewed would stop working
// with nobody to renew it.
func loginKey(body []byte) (string, error) {
	var a tokenAnswer
	if json.Unmarshal(body, &a) != nil || a.AccessToken == "" || !strings.EqualFold(a.TokenType, "Bearer") ||
		strings.ContainsFunc(a.AccessToken, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", errors.New("the service agreed, but its answer has no API key")
	}
	set := func(m json.RawMessage) bool { return len(m) > 0 && string(m) != "null" }
	if set(a.ExpiresIn) || set(a.RefreshToken) {
		return "", errors.New("the service gave a key that expires, which this version of sp doesn't know how to renew")
	}
	return a.AccessToken, nil
}

// refusedLogin is an answer that ends the login, in the words of the service.
func refusedLogin(status int, body []byte) error {
	var e loginError
	_ = json.Unmarshal(body, &e)
	why := e.Description
	if why == "" {
		why = e.Code
	}
	if why == "" {
		return fmt.Errorf("the service refused the login (HTTP %d)", status)
	}
	return fmt.Errorf("the service refused the login: %.300s", why)
}

// send makes one request. Its errors have no query and nothing of a body.
func (d *deviceLogin) send(ctx context.Context, method, at string, form url.Values) (int, []byte, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, at, body)
	if err != nil {
		return 0, nil, err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "sp/"+version)
	resp, err := d.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return 0, nil, fmt.Errorf("%s answered with a redirect, which a login doesn't follow", at)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxLoginAnswer))
	return resp.StatusCode, b, err
}

// openBrowser shows a page to the person at this computer.
func openBrowser(at string) error {
	name, args := "xdg-open", []string{at}
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", at}
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return errors.New("no display")
		}
	}
	if os.Getenv("SSH_CONNECTION") != "" {
		return errors.New("logged in over ssh: the browser would open on the other side")
	}
	c := exec.Command(name, args...)
	if err := c.Start(); err != nil {
		return err
	}
	go func() { _ = c.Wait() }()
	return nil
}

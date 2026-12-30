package proto

import (
	"errors"
	"net"
	"net/url"
)

// Discovery is the answer of GET /.well-known/safepit, which needs no key.
type Discovery struct {
	Version string     `json:"version"`
	Login   *LoginInfo `json:"login,omitempty" doc:"Not there: log in with an API key"`
}

// LoginInfo says who gives API keys to people that agree in a browser.
type LoginInfo struct {
	Issuer string `json:"issuer" doc:"Its /.well-known/oauth-authorization-server has the endpoints (RFC 8414)"`
}

// CheckLoginURL refuses an address that a login must not go to: anything but
// https, except on this machine.
func CheckLoginURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return errors.New("it is not a URL")
	case u.Host == "" || u.Opaque != "":
		return errors.New("it must be a whole URL, like https://app.example.com")
	case u.User != nil:
		return errors.New("it must not have a user or a password in it")
	case u.Scheme == "https":
		return nil
	case u.Scheme != "http":
		return errors.New("it must begin with https://")
	}
	if ip := net.ParseIP(u.Hostname()); u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("it must begin with https://; http:// is only for this machine")
	}
	return nil
}

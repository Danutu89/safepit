package client

import (
	"context"
	"net"
	"net/http"
)

// Apart returns c with connections of its own, which no other client uses.
// heard runs whenever something arrives on one of them, a part of an answer or
// of a handshake.
func (c *Client) Apart(heard func()) *Client {
	own, hc := *c, *c.hc
	if hc.Transport == nil {
		hc.Transport = http.DefaultTransport
	}
	if tr, ok := hc.Transport.(*http.Transport); ok {
		tr = tr.Clone()
		dial := tr.DialContext
		if dial == nil {
			dial = (&net.Dialer{}).DialContext
		}
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return heardConn{conn, heard}, nil
		}
		hc.Transport = tr
	}
	own.hc = &hc
	return &own
}

type heardConn struct {
	net.Conn
	heard func()
}

func (c heardConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.heard()
	}
	return n, err
}

// Health asks the gateway whether it is there. It needs no key, and no node or
// sandbox has a part in the answer.
func (c *Client) Health(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodGet, "/healthz", nil, nil, nil)
}

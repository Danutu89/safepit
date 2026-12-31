package store

import (
	"context"
	"net"
	"syscall"
	"time"
)

// pgSilence is about how long the server may say nothing at all, not even at
// the level of TCP, before a connection to it is given up. A server whose
// machine is gone closes nothing: without a limit the kernel tries for a
// quarter of an hour, and every connection of the pool waits for that. A query
// that takes long is not silence.
const pgSilence = 20 * time.Second

// dialPostgres is how the driver connects.
func dialPostgres(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{
		Timeout:         10 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: pgSilence / 2, Interval: pgSilence / 8, Count: 4},
		Control: func(network, _ string, c syscall.RawConn) error {
			if network == "unix" {
				return nil
			}
			return c.Control(giveUpAfterSilence)
		},
	}
	return d.DialContext(ctx, network, addr)
}

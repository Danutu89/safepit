package runtime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// waitStarted is waitHealthy for a guest that starts: limit 0 is
// DefaultBootTimeout, and reaching it is a StartTimeoutError.
func waitStarted(ctx context.Context, limit, interval time.Duration, dial func(context.Context) (net.Conn, error)) error {
	if limit <= 0 {
		limit = DefaultBootTimeout
	}
	err := waitHealthy(ctx, limit, interval, dial)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return &StartTimeoutError{Limit: limit}
	}
	return err
}

// waitHealthy returns once the guest-agent behind dial answers /healthz.
func waitHealthy(ctx context.Context, timeout, interval time.Duration, dial func(context.Context) (net.Conn, error)) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		if conn, err := dial(ctx); err == nil && healthy(conn) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func healthy(conn net.Conn) bool {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := fmt.Fprintf(conn, "GET /healthz HTTP/1.1\r\nHost: guest\r\nConnection: close\r\n\r\n"); err != nil {
		return false
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

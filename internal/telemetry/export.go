package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/Danutu89/safepit/internal/version"
)

// exporter posts OTLP/HTTP protobuf bodies.
type exporter struct {
	client  *http.Client
	headers [3]http.Header // by signal
	urls    [3]string
	gzip    bool
}

func newExporter(cfg *Config) (*exporter, error) {
	base, err := ParseHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}
	file, err := ParseHeaders(cfg.headersValue)
	if err != nil {
		return nil, err
	}
	t := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: cfg.Timeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if cfg.Certificate != "" {
		pem, err := os.ReadFile(cfg.Certificate)
		if err != nil {
			return nil, fmt.Errorf("OTEL_EXPORTER_OTLP_CERTIFICATE: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("OTEL_EXPORTER_OTLP_CERTIFICATE: no PEM certificate in the file")
		}
		t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	e := &exporter{
		client: &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		urls:   [3]string{cfg.tracesURL, cfg.metricsURL, cfg.logsURL},
		gzip:   cfg.Compression != "none",
	}
	for i, own := range []string{cfg.TracesHeaders, cfg.MetricsHeaders, cfg.LogsHeaders} {
		o, err := ParseHeaders(own)
		if err != nil {
			return nil, err
		}
		h := http.Header{}
		for _, m := range []map[string]string{base, file, o} {
			for k, v := range m {
				h.Set(k, v)
			}
		}
		h.Set("Content-Type", "application/x-protobuf")
		h.Set("User-Agent", "safepit/"+version.Version)
		if e.gzip {
			h.Set("Content-Encoding", "gzip")
		}
		e.headers[i] = h
	}
	return e, nil
}

func (e *exporter) close() { e.client.CloseIdleConnections() }

// retryable are the answers of OTLP/HTTP after which the same body may go again.
func retryable(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

// post sends body for signal, again after a failure that may pass, as long as ctx
// lets it. The error never names the headers.
func (e *exporter) post(ctx context.Context, signal int, body []byte) error {
	if e.gzip {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		z.Write(body)
		z.Close()
		body = b.Bytes()
	}
	wait := 500 * time.Millisecond
	for try := 1; ; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.urls[signal], bytes.NewReader(body))
		if err != nil {
			return errors.New("bad OTLP endpoint")
		}
		req.Header = e.headers[signal].Clone()
		resp, err := e.client.Do(req)
		var after time.Duration
		if err == nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			if resp.StatusCode/100 == 2 {
				return nil
			}
			err = fmt.Errorf("%s answered %d", redactURL(e.urls[signal]), resp.StatusCode)
			if !retryable(resp.StatusCode) {
				return err
			}
			if s, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && s > 0 {
				after = time.Duration(s) * time.Second
			}
		} else {
			var ue interface{ Unwrap() error }
			if errors.As(err, &ue) {
				err = fmt.Errorf("%s: %w", redactURL(e.urls[signal]), ue.Unwrap())
			}
		}
		if try == 3 {
			return err
		}
		if after == 0 {
			after = wait
		}
		wait *= 2
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < after {
			return err
		}
		t := time.NewTimer(after)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
}

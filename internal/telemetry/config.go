package telemetry

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is where and how telemetry is sent: the standard variables of
// OpenTelemetry (FromEnv), which the flags of sp server and sp join may take the
// place of. Without an endpoint nothing is sent.
type Config struct {
	// Endpoint is the base URL: /v1/traces, /v1/metrics and /v1/logs are added.
	// The three others are whole URLs, for one signal.
	Endpoint, TracesEndpoint, MetricsEndpoint, LogsEndpoint string
	// Headers are sent with every export, as name=value,… (they hold the token:
	// never from a flag). HeadersFile has more of them, one per line or
	// separated by commas. The headers of one signal come on top.
	Headers, HeadersFile                         string
	TracesHeaders, MetricsHeaders, LogsHeaders   string
	ServiceName, ResourceAttributes              string
	Sampler, SamplerArg                          string
	Protocol, Compression                        string
	Certificate                                  string // PEM file of CAs for the endpoint
	Timeout                                      time.Duration
	MetricInterval                               time.Duration
	SpanDelay, LogDelay                          time.Duration
	QueueSize, BatchSize                         int
	Disabled                                     bool // OTEL_SDK_DISABLED
	NoTraces, NoMetrics, NoLogs                  bool // OTEL_*_EXPORTER=none
	tracesURL, metricsURL, logsURL, headersValue string
}

// FromEnv reads the variables of OpenTelemetry that Safepit knows.
func FromEnv(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	c := Config{
		Endpoint:           getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
		TracesEndpoint:     getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"),
		MetricsEndpoint:    getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"),
		LogsEndpoint:       getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"),
		Headers:            getenv("OTEL_EXPORTER_OTLP_HEADERS"),
		TracesHeaders:      getenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS"),
		MetricsHeaders:     getenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS"),
		LogsHeaders:        getenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS"),
		HeadersFile:        getenv("SAFEPIT_OTEL_HEADERS_FILE"),
		ServiceName:        getenv("OTEL_SERVICE_NAME"),
		ResourceAttributes: getenv("OTEL_RESOURCE_ATTRIBUTES"),
		Sampler:            getenv("OTEL_TRACES_SAMPLER"),
		SamplerArg:         getenv("OTEL_TRACES_SAMPLER_ARG"),
		Protocol:           first(getenv("OTEL_EXPORTER_OTLP_PROTOCOL"), getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"), getenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL"), getenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL")),
		Compression:        getenv("OTEL_EXPORTER_OTLP_COMPRESSION"),
		Certificate:        getenv("OTEL_EXPORTER_OTLP_CERTIFICATE"),
	}
	var errs []error
	ms := func(name string, into *time.Duration) {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				errs = append(errs, fmt.Errorf("%s %q: want milliseconds, 0 or more", name, v))
				return
			}
			*into = time.Duration(n) * time.Millisecond
		}
	}
	ms("OTEL_EXPORTER_OTLP_TIMEOUT", &c.Timeout)
	ms("OTEL_METRIC_EXPORT_INTERVAL", &c.MetricInterval)
	ms("OTEL_BSP_SCHEDULE_DELAY", &c.SpanDelay)
	ms("OTEL_BLRP_SCHEDULE_DELAY", &c.LogDelay)
	num := func(name string, into *int) {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				errs = append(errs, fmt.Errorf("%s %q: want a number above 0", name, v))
				return
			}
			*into = n
		}
	}
	num("OTEL_BSP_MAX_QUEUE_SIZE", &c.QueueSize)
	num("OTEL_BSP_MAX_EXPORT_BATCH_SIZE", &c.BatchSize)
	if v := strings.TrimSpace(getenv("OTEL_SDK_DISABLED")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("OTEL_SDK_DISABLED %q: want true or false", v))
		}
		c.Disabled = b
	}
	none := func(name string) bool { return strings.EqualFold(strings.TrimSpace(getenv(name)), "none") }
	for _, e := range []struct {
		name string
		into *bool
	}{{"OTEL_TRACES_EXPORTER", &c.NoTraces}, {"OTEL_METRICS_EXPORTER", &c.NoMetrics}, {"OTEL_LOGS_EXPORTER", &c.NoLogs}} {
		v := strings.ToLower(strings.TrimSpace(getenv(e.name)))
		if v != "" && v != "none" && v != "otlp" {
			errs = append(errs, fmt.Errorf("%s %q: want otlp or none", e.name, v))
		}
		*e.into = none(e.name)
	}
	return c, errors.Join(errs...)
}

func first(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// Enabled reports whether c sends anything.
func (c *Config) Enabled() bool {
	if c.Disabled {
		return false
	}
	return c.Endpoint != "" || c.TracesEndpoint != "" && !c.NoTraces || c.MetricsEndpoint != "" && !c.NoMetrics || c.LogsEndpoint != "" && !c.NoLogs
}

// check fills in the defaults and the URLs, and refuses what can't be used.
func (c *Config) check() error {
	switch p := strings.ToLower(strings.TrimSpace(c.Protocol)); p {
	case "", "http/protobuf":
	default:
		return fmt.Errorf("OTEL_EXPORTER_OTLP_PROTOCOL %q: Safepit sends only http/protobuf", c.Protocol)
	}
	switch z := strings.ToLower(strings.TrimSpace(c.Compression)); z {
	case "", "gzip", "none":
	default:
		return fmt.Errorf("OTEL_EXPORTER_OTLP_COMPRESSION %q: want gzip or none", c.Compression)
	}
	if c.Timeout == 0 {
		c.Timeout = 10 * time.Second
	}
	if c.MetricInterval == 0 {
		c.MetricInterval = 60 * time.Second
	}
	if c.SpanDelay == 0 {
		c.SpanDelay = 5 * time.Second
	}
	if c.LogDelay == 0 {
		c.LogDelay = time.Second
	}
	if c.QueueSize == 0 {
		c.QueueSize = 2048
	}
	if c.BatchSize == 0 {
		c.BatchSize = 512
	}
	c.BatchSize = min(c.BatchSize, c.QueueSize)
	if c.MetricInterval < time.Second {
		return fmt.Errorf("OTEL_METRIC_EXPORT_INTERVAL %v: at least 1000", c.MetricInterval)
	}
	var err error
	signal := func(own, path string, off bool) string {
		if off || err != nil {
			return ""
		}
		u := own
		if u == "" && c.Endpoint != "" {
			u = strings.TrimRight(c.Endpoint, "/") + path
		}
		if u == "" {
			return ""
		}
		p, perr := url.Parse(u)
		if perr != nil || p.Scheme != "http" && p.Scheme != "https" || p.Host == "" {
			err = fmt.Errorf("OTLP endpoint: want an http:// or https:// URL, not %q", redactURL(u))
			return ""
		}
		if p.User != nil {
			err = errors.New("OTLP endpoint: put the credentials in OTEL_EXPORTER_OTLP_HEADERS, not in the URL")
			return ""
		}
		return u
	}
	c.tracesURL = signal(c.TracesEndpoint, "/v1/traces", c.NoTraces)
	c.metricsURL = signal(c.MetricsEndpoint, "/v1/metrics", c.NoMetrics)
	c.logsURL = signal(c.LogsEndpoint, "/v1/logs", c.NoLogs)
	if err != nil {
		return err
	}
	if c.HeadersFile != "" {
		b, rerr := os.ReadFile(c.HeadersFile)
		if rerr != nil {
			return fmt.Errorf("OTLP headers file: %w", rerr)
		}
		c.headersValue = strings.ReplaceAll(strings.TrimSpace(string(b)), "\n", ",")
	}
	for _, h := range []string{c.Headers, c.headersValue, c.TracesHeaders, c.MetricsHeaders, c.LogsHeaders} {
		if _, herr := ParseHeaders(h); herr != nil {
			return herr
		}
	}
	return nil
}

// redactURL is u without a password or a query, for a message.
func redactURL(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return "(not a URL)"
	}
	p.User, p.RawQuery = nil, ""
	return p.String()
}

// ParseHeaders reads name=value,… as OTEL_EXPORTER_OTLP_HEADERS has them, with
// the values percent-decoded. The message of an error never has a value.
func ParseHeaders(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" || strings.ContainsAny(k, " \t\r\n:") {
			return nil, errors.New("OTLP headers: want name=value, separated by commas")
		}
		v = strings.TrimSpace(v)
		if d, err := url.PathUnescape(v); err == nil {
			v = d
		}
		if strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("OTLP headers: the value of %s has a line break", k)
		}
		out[k] = v
	}
	return out, nil
}

// ParseAttributes reads key=value,… as OTEL_RESOURCE_ATTRIBUTES has them.
func ParseAttributes(s string) ([]Attr, error) {
	var out []Attr
	for _, part := range strings.Split(s, ",") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("OTEL_RESOURCE_ATTRIBUTES: %q is not key=value", strings.TrimSpace(part))
		}
		v = strings.TrimSpace(v)
		if d, err := url.PathUnescape(v); err == nil {
			v = d
		}
		out = append(out, String(k, v))
	}
	return out, nil
}

package main

import (
	"flag"
	"os"

	"github.com/Danutu89/safepit/internal/telemetry"
)

// otelFlags take the place of the variables of OpenTelemetry that they name.
// The headers, which hold the token, come only from the environment or from a
// file: every process of the machine can read arguments.
type otelFlags struct {
	endpoint, service, attributes, headersFile *string
}

func addOtelFlags(fs *flag.FlagSet, o *otelFlags) {
	o.endpoint = fs.String("otel-endpoint", "", "`URL` of an OpenTelemetry collector or service that takes OTLP over HTTP, such as https://tracely.example.com: traces, metrics and logs go to its /v1/traces, /v1/metrics and /v1/logs (default: $OTEL_EXPORTER_OTLP_ENDPOINT, else nothing is sent)")
	o.service = fs.String("otel-service-name", "", "service.name of what is sent (default: $OTEL_SERVICE_NAME, else safepit-server, safepit-gateway or safepit-node by --role)")
	o.attributes = fs.String("otel-resource-attributes", "", "`key=value,...` of this process for what is sent, such as deployment.environment.name=staging (default: $OTEL_RESOURCE_ATTRIBUTES)")
	o.headersFile = fs.String("otel-headers-file", os.Getenv("SAFEPIT_OTEL_HEADERS_FILE"), "`FILE` of the headers to send, as name=value, one per line, such as Authorization=Bearer <token>; beside those of $OTEL_EXPORTER_OTLP_HEADERS")
	hideEnv(fs, "otel-headers-file", "SAFEPIT_OTEL_HEADERS_FILE")
}

// config is the telemetry of the environment, with what the flags say instead.
func (o *otelFlags) config() (telemetry.Config, error) {
	c, err := telemetry.FromEnv(os.Getenv)
	if err != nil {
		return c, err
	}
	for _, f := range []struct{ flag, into *string }{
		{o.endpoint, &c.Endpoint}, {o.service, &c.ServiceName}, {o.attributes, &c.ResourceAttributes}, {o.headersFile, &c.HeadersFile},
	} {
		if *f.flag != "" {
			*f.into = *f.flag
		}
	}
	return c, nil
}

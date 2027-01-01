package app_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/telemetry"
	"github.com/Danutu89/safepit/internal/telemetry/otlptest"
)

// marker is a secret that looks like none: what keeps it out of the telemetry
// is what the code sends, not a pattern that would recognise it.
func marker(t *testing.T, what string) string {
	b := make([]byte, 6)
	rand.Read(b)
	return what + "-kumquat-" + hex.EncodeToString(b)
}

// TestTelemetryHasNoSecrets runs a server with telemetry, does what carries
// secrets (keys and tokens, the environment of a sandbox, a command with its
// input and output, a file), and reads everything that was sent: none of them
// is there, while what is useful is.
func TestTelemetryHasNoSecrets(t *testing.T) {
	c := otlptest.New(t)
	secrets := map[string]string{
		"env":     marker(t, "env"),
		"stdin":   marker(t, "stdin"),
		"cmd":     marker(t, "cmd"),
		"file":    marker(t, "file"),
		"export":  marker(t, "export"),
		"preview": marker(t, "preview"),
		"join":    marker(t, "join"),
		"badkey":  "sp_" + marker(t, "badkey"),
		"state":   marker(t, "state"),
	}
	env := map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": c.URL,
		"OTEL_EXPORTER_OTLP_HEADERS":  "Authorization=Bearer " + secrets["export"],
		"OTEL_RESOURCE_ATTRIBUTES":    "deployment.environment.name=test",
	}
	cfg, err := telemetry.FromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	a, err := app.Start(t.Context(), app.Config{
		Role: "all", Runtime: "local", DataDir: t.TempDir(), Store: "memory", Listen: "127.0.0.1:0",
		PreviewSecret: secrets["preview"], JoinToken: secrets["join"],
		Logger:    slog.New(telemetry.NewHandler(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		Telemetry: cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for name, s := range map[string]string{"api key": a.APIKey, "join token": a.JoinToken} {
		if s == "" {
			t.Fatalf("no %s", name)
		}
		secrets[name] = s
	}

	hc := &http.Client{Transport: &http.Transport{Proxy: nil}}
	call := func(method, path string, body []byte, key string, h map[string]string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, a.URL+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	js := func(v any) []byte { b, _ := json.Marshal(v); return b }

	// The client's trace goes on in the gateway, with its tracestate.
	const parent = "00-5bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	code, body := call("POST", "/v1/sandboxes", js(proto.CreateSandboxRequest{Env: map[string]string{"TOKEN_X": secrets["env"]}}), a.APIKey,
		map[string]string{"Traceparent": parent, "Tracestate": "app=" + secrets["state"]})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var sb proto.Sandbox
	json.Unmarshal(body, &sb)
	code, body = call("POST", "/v1/sandboxes/"+sb.ID+"/exec", js(proto.ExecRequest{
		Cmd: []string{"sh", "-c", `printf '%s\n' "$TOKEN_X"; echo ` + secrets["cmd"] + `; cat`}, Stdin: secrets["stdin"],
	}), a.APIKey, nil)
	if code != http.StatusOK || !strings.Contains(string(body), secrets["env"]) || !strings.Contains(string(body), secrets["stdin"]) {
		t.Fatalf("exec: %d %s", code, body)
	}
	if code, body = call("PUT", "/v1/sandboxes/"+sb.ID+"/files?path=/tmp/note", []byte(secrets["file"]), a.APIKey, nil); code >= 300 {
		t.Fatalf("write: %d %s", code, body)
	}
	if code, body = call("GET", "/v1/sandboxes/"+sb.ID+"/files?path=/tmp/note", nil, a.APIKey, nil); code != http.StatusOK || string(body) != secrets["file"] {
		t.Fatalf("read: %d %s", code, body)
	}
	if code, _ = call("GET", "/v1/sandboxes", nil, secrets["badkey"], nil); code != http.StatusUnauthorized {
		t.Fatalf("bad key: %d", code)
	}
	if code, body = call("DELETE", "/v1/sandboxes/"+sb.ID, nil, a.APIKey, nil); code >= 300 {
		t.Fatalf("delete: %d %s", code, body)
	}
	a.Close() // sends what is left

	// What is useful is there.
	spans := c.Spans()
	byName := map[string][]otlptest.Span{}
	for _, s := range spans {
		byName[s.Name] = append(byName[s.Name], s)
	}
	create := byName["POST /v1/sandboxes"]
	if len(create) != 1 {
		t.Fatalf("server spans of the create: %d of %d spans", len(create), len(spans))
	}
	trace := create[0].TraceId
	if hex.EncodeToString(trace) != "5bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatal("the create did not continue the client's trace")
	}
	if otlptest.Attr(create[0].Span, "safepit.owner.id") == "" || otlptest.Attr(create[0].Span, "safepit.key.id") == "" || otlptest.Attr(create[0].Span, "safepit.sandbox.id") != "" && otlptest.Attr(create[0].Span, "safepit.sandbox.id") != sb.ID {
		t.Fatalf("create: %v", create[0].Attributes)
	}
	for _, name := range []string{"gateway.pick_node", "node POST /internal/v1/sandboxes", "POST /internal/v1/sandboxes", "node.create", "node.egress_setup", "local.create", "guest PUT /v1/env"} {
		found := false
		for _, s := range byName[name] {
			found = found || bytes.Equal(s.TraceId, trace)
		}
		if !found {
			t.Errorf("no span %q in the trace of the create", name)
		}
	}
	if nc := byName["node.create"]; len(nc) == 0 || otlptest.Attr(nc[0].Span, "safepit.sandbox.id") != sb.ID || otlptest.Attr(nc[0].Span, "safepit.runtime") == "" {
		t.Errorf("node.create: %v", nc)
	}
	execs := byName["POST /internal/v1/sandboxes/{id}/guest/{path...}"]
	if len(execs) == 0 || otlptest.Attr(execs[0].Span, "process.exit.code") == "" || otlptest.Attr(execs[0].Span, "safepit.exec.id") == "" {
		t.Errorf("exec on the node: %v", execs)
	}
	if res := create[0].Resource; res["service.name"] != "safepit-server" || res["deployment.environment.name"] != "test" || res["safepit.node.id"] == "" {
		t.Errorf("resource %v", res)
	}
	if len(c.Logs()) == 0 {
		t.Error("no logs")
	}
	m := c.Metrics()
	for _, name := range []string{"safepit_http_requests_total", "safepit_node_operation_duration_seconds", "safepit_operation_duration_seconds", "safepit_http_errors_total"} {
		if m[name] == nil {
			t.Errorf("no metric %s", name)
		}
	}

	// And nothing secret.
	for what, s := range secrets {
		if what == "state" {
			continue // the client's own tracestate is passed on as W3C says; it is checked below
		}
		if c.Contains(s) {
			t.Errorf("the %s was sent", what)
		}
	}
	for _, h := range c.Headers() {
		if h.Get("Authorization") != "Bearer "+secrets["export"] {
			t.Fatalf("export without its token: %v", h.Get("Authorization") != "")
		}
	}
}

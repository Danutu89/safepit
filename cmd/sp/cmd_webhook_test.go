package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestWebhookCommands(t *testing.T) {
	setupTestHome(t)
	var got string // the last change that the server was asked for
	h := proto.Webhook{ID: "wh1", URL: "https://a.test", Events: []string{"sandbox.lost"}, Description: "x\x1b[31m"}
	d := proto.WebhookDelivery{ID: "dlv_1", Type: "webhook.test", State: "delivered", Status: 204, Attempts: 1, CreatedAt: time.Now(), Payload: json.RawMessage("{}")}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodGet {
			got = r.Method + " " + r.URL.Path + " " + string(b)
		}
		withSecret := h
		withSecret.Secret = "whsec_test"
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/webhooks", "POST /v1/webhooks/wh1/rotate":
			json.NewEncoder(w).Encode(withSecret)
		case "GET /v1/webhooks":
			json.NewEncoder(w).Encode([]proto.Webhook{h})
		case "PATCH /v1/webhooks/wh1":
			json.NewEncoder(w).Encode(h)
		case "DELETE /v1/webhooks/wh1":
			w.WriteHeader(http.StatusNoContent)
		case "GET /v1/webhooks/wh1/deliveries":
			json.NewEncoder(w).Encode([]proto.WebhookDelivery{d})
		case "POST /v1/webhooks/wh1/test", "POST /v1/webhooks/wh1/deliveries/dlv_1/retry":
			json.NewEncoder(w).Encode(proto.WebhookDelivery{ID: "dlv_1", State: "pending", Payload: json.RawMessage("{}")})
		default:
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(proto.Error{Error: "webhook not found"})
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")

	for _, c := range []struct {
		args, asked, out, err string
	}{
		{args: "create --events sandbox.lost,sandbox.error https://a.test", asked: `POST /v1/webhooks {"url":"https://a.test","events":["sandbox.lost","sandbox.error"]}`, out: "wh1\nwhsec_test\n"},
		{args: "ls", out: "wh1  enabled  sandbox.lost  https://a.test  x\\x1b[31m"},
		{args: "ls --json", out: `"id": "wh1"`},
		{args: "set --events all --disable wh1", asked: `PATCH /v1/webhooks/wh1 {"events":[],"disabled":true}`},
		{args: "set --enable --description= wh1", asked: `PATCH /v1/webhooks/wh1 {"description":"","disabled":false}`},
		{args: "set --url-to https://b.test wh1", asked: `PATCH /v1/webhooks/wh1 {"url":"https://b.test"}`},
		{args: "set wh1", err: "nothing to change"},
		{args: "set --enable --disable wh1", err: "exclude"},
		{args: "rotate wh1", asked: "POST /v1/webhooks/wh1/rotate ", out: "whsec_test\n"},
		{args: "test wh1", asked: "POST /v1/webhooks/wh1/test ", out: "delivered (http 204)\n"},
		{args: "deliveries wh1", out: "http 204"},
		{args: "retry wh1 dlv_1", asked: "POST /v1/webhooks/wh1/deliveries/dlv_1/retry ", out: "pending\n"},
		{args: "rm wh1", asked: "DELETE /v1/webhooks/wh1 "},
		{args: "rm wh2", err: "webhook not found"},
		{args: "rm", err: "usage"},
		{args: "", err: "usage"},
		{args: "nothing", err: "unknown webhook command"},
	} {
		got = ""
		out, _ := captureCLI(t, nil)
		err := cmdWebhook(strings.Fields(c.args))
		if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("webhook %s: %v, want %q", c.args, err, c.err)
		}
		if c.asked != "" && got != c.asked {
			t.Errorf("webhook %s asked for %q, want %q", c.args, got, c.asked)
		}
		if !strings.Contains(out.String(), c.out) {
			t.Errorf("webhook %s printed %q, want %q", c.args, out, c.out)
		}
	}

	d.State, d.Status, d.Error = "pending", 500, "http 500" // to be tried again later
	captureCLI(t, nil)
	if err := cmdWebhook([]string{"test", "wh1"}); err == nil || !strings.Contains(err.Error(), "http 500") {
		t.Errorf("a test that failed: %v", err)
	}
}

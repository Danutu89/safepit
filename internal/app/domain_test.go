package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A domain written with capitals, spaces or the final dot of DNS is the same
// domain: preview hosts must be recognized under the name browsers send.
func TestDomainAsBrowsersSendIt(t *testing.T) {
	for _, domain := range []string{"example.com", "Example.COM", "example.com.", " example.com "} {
		a, err := Start(context.Background(), Config{
			Role: "gateway", DataDir: t.TempDir(), Listen: "127.0.0.1:0", Store: "memory", Domain: domain,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest("GET", a.URL+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "3000-nosuch.safepit.example.com"
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		a.Close()
		if !strings.Contains(string(body), "sandbox not found") {
			t.Errorf("domain %q: a preview host is not recognized: %d %s", domain, resp.StatusCode, body)
		}
	}
}

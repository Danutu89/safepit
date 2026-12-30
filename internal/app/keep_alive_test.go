package app

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/gateway"
)

// Clients are told to keep an idle connection between two calls, on every answer
// of the API, and for less time than the server itself keeps it: whoever closes
// first must be the client, or a request can meet the close on its way.
func TestAPITellsClientsToKeepTheConnection(t *testing.T) {
	a := startAll(t, Config{Domain: "example.com", Listen: "127.0.0.1:0"})
	if gateway.KeepAlive >= a.srv.IdleTimeout {
		t.Errorf("clients keep a connection for %v, the server for %v", gateway.KeepAlive, a.srv.IdleTimeout)
	}
	do := func(method, path, host, body string) (*http.Response, string) {
		req, err := http.NewRequest(method, a.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			req.Host = host
		}
		req.Header.Set("Authorization", "Bearer "+a.APIKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	_, body := do("POST", "/v1/sandboxes", "", "{}")
	var sb struct{ ID string }
	if err := json.Unmarshal([]byte(body), &sb); err != nil || sb.ID == "" {
		t.Fatalf("create: %s", body)
	}
	for _, c := range []struct {
		method, path, host, body, want string
		status                         int
	}{
		{"GET", "/v1/me", "", "", "timeout=50", 200},
		{"GET", "/v1/nothing", "", "", "timeout=50", 404},
		// The answer of the guest, which passes through.
		{"POST", "/v1/sandboxes/" + sb.ID + "/exec", "", `{"shell":"true"}`, "timeout=50", 200},
		{"POST", "/mcp/" + sb.ID, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "timeout=50", 200},
		// A preview is a page of the app; here nothing listens yet.
		{"GET", "/", "3000-" + sb.ID + ".safepit.example.com", "", "", 502},
	} {
		resp, body := do(c.method, c.path, c.host, c.body)
		if got := resp.Header.Get("Keep-Alive"); resp.StatusCode != c.status || got != c.want {
			t.Errorf("%s %s%s: %d, Keep-Alive %q, want %d and %q\n%s", c.method, c.host, c.path, resp.StatusCode, got, c.status, c.want, body)
		}
	}
}

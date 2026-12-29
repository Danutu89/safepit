package egress

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// Clients that can do without a WebSocket have to hear that they can't have
// one, instead of a request that arrives without the header it was about.
func TestWebSocketToCredentialHost(t *testing.T) {
	calls := 0
	up := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer up.Close()
	plain := httptest.NewServer(up.Config.Handler)
	defer plain.Close()
	_, c, _ := injecting(t, up, proto.Credential{Domain: "127.0.0.1", Header: "Authorization", Value: "Bearer " + canary, AllowHTTP: true})
	ask := func(url, upgrade string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", upgrade)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	for _, url := range []string{up.URL, plain.URL} {
		if resp := ask(url, "WebSocket"); resp.StatusCode != http.StatusUpgradeRequired || resp.Header.Get("Upgrade") == "" || calls != 0 {
			t.Errorf("%s: %d %v, %d calls", url, resp.StatusCode, resp.Header, calls)
		}
	}
	// curl --http2 offers this with an ordinary request.
	if resp := ask(plain.URL, "h2c"); resp.StatusCode != http.StatusOK || calls != 1 {
		t.Errorf("h2c: %d, %d calls", resp.StatusCode, calls)
	}
}

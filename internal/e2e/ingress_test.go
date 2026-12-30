package e2e

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// A reverse proxy on the machine of the node serves a sandbox while there is no
// gateway.
func TestIngressWithoutTheGateway(t *testing.T) {
	gw := plainGateway(t, app.Config{})
	key, err := gw.Gateway.CreateAPIKey(t.Context(), "o", "k")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(shortTemp(t), "in")
	cfg := app.Config{Role: "node", Runtime: "local", DataDir: shortTemp(t), NodeID: "node1", GatewayURL: gw.URL, JoinToken: gw.JoinToken,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	cfg.Ingress.Dir = dir
	n, err := app.Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	c := &api{t: t, base: gw.URL, key: key, hc: &http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second}}

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "site "+r.URL.Path) }))
	defer site.Close()
	u, _ := url.Parse(site.URL)
	port, _ := strconv.Atoi(u.Port())
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{Ingress: &proto.IngressRequest{Port: port}}, &sb); code != 201 {
		t.Fatalf("create: %d", code)
	}
	if sb.Ingress == nil || sb.Ingress.Port != port || sb.Ingress.Socket != filepath.Join(dir, sb.ID+".sock") {
		t.Fatalf("ingress: %+v", sb.Ingress)
	}
	proxy := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.Out.URL.Scheme, r.Out.URL.Host = "http", "sandbox" },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sb.Ingress.Socket)
		}},
	})
	defer proxy.Close()
	get := func(path string) {
		t.Helper()
		resp, err := http.Get(proxy.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if b, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(b) != "site "+path {
			t.Fatalf("%s: %d %q", path, resp.StatusCode, b)
		}
	}
	get("/with")
	gw.Close()
	if _, err := net.DialTimeout("tcp", gw.URL[len("http://"):], time.Second); err == nil {
		t.Fatal("the gateway still answers")
	}
	proxy.CloseClientConnections()
	get("/without")

	n.Close()
	if _, err := os.Lstat(sb.Ingress.Socket); err == nil {
		t.Error("the socket outlived the sandbox")
	}
}

// Flags that can't work stop the start instead of every create.
func TestIngressFlagsAreChecked(t *testing.T) {
	cfg := app.Config{Role: "all", Runtime: "local", DataDir: shortTemp(t), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	cfg.Ingress.Group = "no-such-group-here"
	if a, err := app.Start(t.Context(), cfg); err == nil {
		a.Close()
		t.Error("started")
	}
}

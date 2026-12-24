package app_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
)

func TestReusePortTwoListenersSamePort(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("SO_REUSEPORT is not supported on %s (only linux and darwin)", runtime.GOOS)
	}
	ctx := context.Background()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := app.Start(ctx, app.Config{
		Role: "gateway", Store: "memory", DataDir: t.TempDir(), Listen: "127.0.0.1:0",
		ReusePort: true, Logger: lg,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	u, err := url.Parse(a.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, err := app.Start(ctx, app.Config{
		Role: "gateway", Store: "memory", DataDir: t.TempDir(), Listen: u.Host,
		ReusePort: true, Logger: lg,
	})
	if err != nil {
		t.Fatalf("second listener on %s with SO_REUSEPORT: %v", u.Host, err)
	}
	defer b.Close()

	hc := &http.Client{Transport: &http.Transport{Proxy: nil}}
	for i := 0; i < 20; i++ {
		resp, err := hc.Get("http://" + u.Host + "/healthz")
		if err != nil {
			t.Fatalf("GET /healthz #%d: %v", i, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /healthz #%d: status %d", i, resp.StatusCode)
		}
	}
}

package e2e

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// The app behind a preview must see the path the browser asked for: "//",
// "/./", ".." and %2F used to be cleaned or decoded on the way, some of them
// answered with a redirect to the node's internal path.
func TestPreviewKeepsPathAsSent(t *testing.T) {
	_, c := start(t, app.Config{})
	checkPreviewPaths(t, c.do, strings.TrimPrefix(c.base, "http://"))
}

// The same through a replica that relays to the one holding the tunnel.
func TestPreviewKeepsPathAsSentThroughRelay(t *testing.T) {
	env := startHA(t, haOpts{})
	c := env.apiB
	checkPreviewPaths(t, c.do, strings.TrimPrefix(c.base, "http://"))
}

func checkPreviewPaths(t *testing.T, do func(method, path string, body, out any) int, addr string) {
	t.Helper()
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.RequestURI)
	}))
	defer dev.Close()
	_, port, _ := net.SplitHostPort(dev.Listener.Addr().String())
	var sb proto.Sandbox
	if code := do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	for _, p := range []string{
		"/", "/plain?a=1", "/a//b", "//cdn/x.js", "/a/./b", "/a/../b", "/../../../x",
		"/@scope%2Fpkg", "/a%20b", "/a%2F%2Fb?u=http://x/y", "/dir/",
	} {
		// A raw request: Go's client would tidy some of these up itself.
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s-%s.safepit.safepit-test.local\r\nConnection: close\r\n\r\n", p, port, sb.ID)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		b, _ := io.ReadAll(resp.Body)
		conn.Close()
		if resp.StatusCode != http.StatusOK || string(b) != p {
			t.Errorf("GET %s: app saw %q (status %d, Location %q)", p, b, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
}

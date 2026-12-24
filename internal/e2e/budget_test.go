//go:build !race

package e2e

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// The regression guard for the request path, from the client through the
// gateway, the node and the guest and back: allocations per request, never
// time. A request that starts to buffer a body, to open a connection or to go
// round a loop once more shows up here. The count is of the whole process, so
// the background work of a node is in it, and it differs a little between Go
// versions: the budgets are about 1.6 times what was measured, and the least of
// a few rounds counts. Lower them with the change that makes a request cheaper.
//
// Not under the race detector, which allocates on its own.
func TestRequestAllocBudget(t *testing.T) {
	_, c := start(t, app.Config{})
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code/100 != 2 {
		t.Fatalf("create: status %d", code)
	}
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") }))
	defer dev.Close()
	_, port, _ := net.SplitHostPort(dev.Listener.Addr().String())
	request := func(method, path string, body []byte) func() error {
		return func() error {
			req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+c.key)
			if path == "/" {
				req.Host = port + "-" + sb.ID + ".safepit.safepit-test.local"
			}
			resp, err := c.hc.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			_, err = io.Copy(io.Discard, resp.Body)
			if err == nil && resp.StatusCode/100 != 2 {
				err = fmt.Errorf("status %d", resp.StatusCode)
			}
			return err
		}
	}
	box := "/v1/sandboxes/" + sb.ID
	file := box + "/files?path=" + url.QueryEscape("a.txt")
	kib := []byte(strings.Repeat("x", 1<<10))

	ops := []struct {
		name string
		most float64
		run  func() error
	}{
		{"get", 300, request("GET", box, nil)},
		{"exec", 850, request("POST", box+"/exec", []byte(`{"cmd":["true"]}`))},
		{"write 1 KiB", 600, request("PUT", file, kib)},
		{"read 1 KiB", 500, request("GET", file, nil)},
		{"preview", 700, request("GET", "/", nil)}, // the sandbox's own server is in the count
	}
	for _, op := range ops {
		var err error
		least := -1.0
		for range 3 {
			n := testing.AllocsPerRun(30, func() {
				if e := op.run(); e != nil {
					err = e
				}
			})
			if err != nil {
				t.Fatalf("%s: %v", op.name, err)
			}
			if least < 0 || n < least {
				least = n
			}
		}
		t.Logf("%-12s %.0f allocations", op.name, least)
		if least > op.most {
			t.Errorf("%s allocates %.0f times, more than its budget of %.0f", op.name, least, op.most)
		}
	}
}

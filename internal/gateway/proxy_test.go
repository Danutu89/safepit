package gateway

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/iotest"
)

// A node may answer (exec streams do) while the gateway is still copying the
// request body to it. The response must reach the client whole.
func TestProxyToNodeEarlyResponse(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.EnableFullDuplex(); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusOK)
		rc.Flush()
		n, _ := io.Copy(io.Discard, r.Body)
		if n != 64<<10 {
			t.Errorf("node read %d body bytes, want %d", n, 64<<10)
		}
		io.WriteString(w, "exit")
	}))
	defer node.Close()
	s := &Server{}
	nc := newNodeConn("n1", "tok", node.URL)
	defer nc.close()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.proxyToNode(w, r, nc, "/x", nil)
	}))
	defer gw.Close()

	body := bytes.Repeat([]byte("a"), 64<<10)
	for i := 0; i < 20; i++ {
		// HalfReader hides the concrete type, so the length is set by hand.
		req, err := http.NewRequest(http.MethodPost, gw.URL, iotest.HalfReader(bytes.NewReader(body)))
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = int64(len(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(got) != "exit" {
			t.Fatalf("request %d: body %q, err %v", i, got, err)
		}
	}
}

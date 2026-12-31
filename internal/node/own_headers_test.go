package node

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// headerRuntime answers every request to a guest, on either port, and notes
// its headers.
type headerRuntime struct {
	*bindRuntime
	seen chan http.Header
}

func (r *headerRuntime) Dial(context.Context, string, uint32) (net.Conn, error) {
	c, guest := net.Pipe()
	go func() {
		defer guest.Close()
		req, err := http.ReadRequest(bufio.NewReader(guest))
		if err != nil {
			return
		}
		r.seen <- req.Header
		(&http.Response{StatusCode: http.StatusNoContent, ProtoMajor: 1, ProtoMinor: 1, Close: true}).Write(guest)
	}()
	return c, nil
}

// A sandbox gets no header of Safepit but those its agent reads, also not one
// that a newer gateway sends and this node doesn't know.
func TestOnlyTheAgentsHeadersReachASandbox(t *testing.T) {
	rt := &headerRuntime{newBindRuntime(t), make(chan http.Header, 1)}
	n := New(Config{ID: "n1", Runtime: rt})
	t.Cleanup(func() { n.Close() })
	e := n.newEntry("sb1", nil)
	e.setSpec(runtime.Spec{ID: "sb1"})
	e.state.set(proto.StateRunning)
	n.sbx["sb1"] = e
	n.SetToken("node-token")

	for _, c := range []struct {
		path string
		want []string // of Safepit's headers
	}{
		{"guest/v1/files", []string{proto.HeaderKeepOutput, proto.HeaderLogLimit, proto.HeaderStopAfter, proto.HeaderWindow}},
		{"guest/v1/tcp/80", []string{proto.HeaderKeepOutput, proto.HeaderLogLimit, proto.HeaderStopAfter, proto.HeaderWindow}},
		{"preview/80/", []string{proto.HeaderPreviewPort}},
	} {
		req := httptest.NewRequest("GET", "/internal/v1/sandboxes/sb1/"+c.path, nil)
		for _, h := range []string{proto.HeaderNodeToken, proto.HeaderActor, proto.HeaderBy, proto.HeaderOwner, proto.HeaderErrors,
			proto.HeaderPreviewPath, proto.HeaderPreviewBrowser, proto.HeaderPreviewPort, proto.HeaderExecID, "X-Safepit-From-The-Future",
			proto.HeaderKeepOutput, proto.HeaderLogLimit, proto.HeaderStopAfter, proto.HeaderWindow} {
			req.Header.Set(h, "7")
		}
		req.Header["x-safepit-lower"] = []string{"7"}
		req.Header.Set(proto.HeaderNodeToken, "node-token")
		req.Header.Set("X-Safepitfall", "the program's own")
		req.Header.Set("Authorization", "the program's own")
		rec := httptest.NewRecorder()
		n.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", c.path, rec.Code, rec.Body)
		}
		got := <-rt.seen
		var own []string
		for h := range got {
			if len(h) > 10 && h[:10] == "X-Safepit-" {
				own = append(own, h)
			}
		}
		slices.Sort(own)
		if !slices.Equal(own, c.want) {
			t.Errorf("%s: the sandbox got %v, want %v", c.path, own, c.want)
		}
		if got.Get("X-Safepitfall") == "" || got.Get("Authorization") == "" {
			t.Errorf("%s: the sandbox didn't get its own headers: %v", c.path, got)
		}
		if p := got.Get(proto.HeaderPreviewPort); c.path == "preview/80/" && p != "80" {
			t.Errorf("the port is %q", p)
		}
	}
}

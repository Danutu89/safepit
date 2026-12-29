package gateway

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ws"
)

// A desktop that doesn't take the connection is an ordinary answer, which says
// nothing of the node's address or token.
func TestDesktopRefusesAViewer(t *testing.T) {
	s := newDeskServer(t, nil)
	link := s.link("").URL
	for _, tc := range []struct {
		name, why string
		node      http.HandlerFunc
	}{
		{"its own error", "the desktop is not running", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 409, proto.Error{Error: "the desktop is not running"})
		}},
		{"nothing readable", "the desktop refused the connection", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "<b>10.9.8.7</b>", 500) }},
		{"an empty error", "the desktop refused the connection", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 500, proto.Error{}) }},
		{"the gateway's token", "node unreachable", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 401, proto.Error{Error: "bad token tok"}) }},
		{"no answer", "node unreachable", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
	} {
		s.nodes.put(newNodeConn("n1", "tok", serveNode(t, tc.node)))
		_, err := s.watch(link)
		var se *ws.StatusError
		if !errors.As(err, &se) {
			t.Fatalf("%s: %v", tc.name, err)
		}
		b, _ := io.ReadAll(se.Response.Body)
		se.Response.Body.Close()
		if got := string(b); se.Response.StatusCode != 502 || !strings.Contains(got, tc.why) ||
			strings.Contains(got, "10.9.8.7") || strings.Contains(got, "token tok") || strings.Contains(got, "127.0.0.1") {
			t.Errorf("%s: %d %s, want 502 %q", tc.name, se.Response.StatusCode, b, tc.why)
		}
	}
	nc, _ := s.nodes.get("n1")
	s.nodes.removeIfSame("n1", nc)
	if resp := s.get(link, nil); resp.StatusCode != 503 {
		t.Errorf("the page without its node: %d", resp.StatusCode)
	}
	eventually(t, "nobody counts as a viewer", func() bool { return s.viewers.count("sbdesk") == 0 })
}

// What ends the desktop's side is told apart: a desktop that let go of an idle
// viewer from one that was lost, which the page may open again.
func TestDesktopEndsAViewer(t *testing.T) {
	s := newDeskServer(t, nil)
	link := s.link("").URL
	for _, tc := range []struct {
		name string
		end  func(c *ws.Conn)
		code int
		why  string
	}{
		{"idle", func(c *ws.Conn) { c.Close(ws.CloseNormal, "idle") }, ws.CloseNormal, "idle"},
		{"broken", func(c *ws.Conn) { c.Close(ws.CloseInternal, "secret of the desktop") }, ws.CloseInternal, "the connection to the desktop was lost"},
	} {
		s.nodes.put(newNodeConn("n1", "tok", serveNode(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ws.Accept(w, r, 1<<20)
			if err != nil {
				t.Error(err)
				return
			}
			_ = c.Write([]byte("screen"))
			tc.end(c)
		}))))
		wantEnd(t, s.mustWatch(link), tc.code, tc.why)
	}
}

// A viewer that speaks something else is let go, and the desktop gets none of it.
func TestDesktopViewerBreaksTheProtocol(t *testing.T) {
	s := newDeskServer(t, nil)
	view, control := s.link("").URL, s.link(`{"view_only":false}`).URL
	for _, link := range []string{view, control} {
		c := s.mustWatch(link)
		_ = c.WriteText([]byte("hello"))
		wantEnd(t, c, ws.CloseProtocol, "binary messages only")
	}
	c := s.mustWatch(view)
	_ = c.Write([]byte("not a viewer of a desktop"))
	wantEnd(t, c, ws.ClosePolicy, "")
	eventually(t, "the viewers are gone", func() bool { return s.viewers.count("sbdesk") == 0 })
	s.node.waitGot(t, "")
}

// A store that doesn't answer is no revocation: the viewer stays, and goes at
// the first check that finds the key revoked.
func TestDesktopViewerOutlivesAStoreFailure(t *testing.T) {
	st := newBadStore()
	s := &deskServer{testServer: newTestServer(t, st, func(c *Config) { c.TunnelKeyCheck = 10 * time.Millisecond }), node: &deskNode{}}
	s.addNode(s.node)
	s.addDesk("sbdesk", "token", nil)
	s.gw = httptestServer(t, s.Handler())
	c := s.mustWatch(s.link(`{"view_only":false}`).URL)
	st.breaks("GetSandbox", 1)
	eventually(t, "a few checks fail", func() bool { return st.called("GetSandbox") >= 3 })
	_ = c.Write([]byte("still here"))
	s.node.waitGot(t, "still here")
	if err := st.RevokeAPIKey(t.Context(), s.keyID("a"), time.Now()); err != nil {
		t.Fatal(err)
	}
	st.mend()
	wantClosed(t, c, "revoked")
}

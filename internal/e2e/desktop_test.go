package e2e

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ws"
	"github.com/Danutu89/safepit/internal/x11/x11test"
)

// startDesktop runs what the desktop of a template is made of: a real Xvnc, and
// on port 6080 a page with a WebSocket to it. It returns its display.
func startDesktop(t *testing.T) int {
	t.Helper()
	display, socket := x11test.StartVNC(t)
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(proto.DesktopPort)))
	if err != nil {
		t.Skipf("the port of the desktop is taken: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ws.Requested(r) {
			io.WriteString(w, "the page of the desktop")
			return
		}
		rfb, err := net.Dial("unix", socket)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer rfb.Close()
		c, err := ws.Accept(w, r, 1<<20)
		if err != nil {
			return
		}
		defer c.Close(ws.CloseNormal, "")
		go func() {
			defer rfb.Close()
			for {
				b, _, err := c.Read()
				if err != nil {
					return
				}
				if _, err := rfb.Write(b); err != nil {
					return
				}
			}
		}()
		b := make([]byte, 64<<10)
		for {
			n, err := rfb.Read(b)
			if err != nil || c.Write(b[:n]) != nil {
				return
			}
		}
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return display
}

func createDesktop(t *testing.T, c *api, display int) string {
	t.Helper()
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{
		PreviewAuth: "token", Env: map[string]string{"DISPLAY": ":" + strconv.Itoa(display)},
	}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	return sb.ID
}

func (a *api) desktopLink(id string, viewOnly bool) string {
	a.t.Helper()
	var l proto.DesktopStream
	if code := a.do("POST", "/v1/sandboxes/"+id+"/desktop/stream", proto.DesktopStreamRequest{ViewOnly: &viewOnly}, &l); code != http.StatusCreated || l.ViewOnly != viewOnly {
		a.t.Fatalf("link: %d %+v", code, l)
	}
	return l.URL
}

func (a *api) act(id string, action proto.DesktopAction) proto.Point {
	a.t.Helper()
	var at proto.Point
	if code := a.do("POST", "/v1/sandboxes/"+id+"/desktop/action", action, &at); code != http.StatusOK {
		a.t.Fatalf("%s: %d", action.Action, code)
	}
	return at
}

type asHost struct {
	rt   http.RoundTripper
	host string
}

func (h asHost) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = h.host
	return h.rt.RoundTrip(r)
}

// vnc is a VNC client on the WebSocket of a link.
type vnc struct {
	t    *testing.T
	c    *ws.Conn
	rest []byte
}

func (a *api) dialLink(link string) (*ws.Conn, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	return ws.Dial(a.t.Context(), asHost{a.hc.Transport, u.Host}, a.base+u.Path+"websockify", nil, 8<<20)
}

func (v *vnc) Read(p []byte) (int, error) {
	for len(v.rest) == 0 {
		b, _, err := v.c.Read()
		if err != nil {
			return 0, err
		}
		v.rest = b
	}
	n := copy(p, v.rest)
	v.rest = v.rest[n:]
	return n, nil
}

func (v *vnc) read(n int) []byte {
	v.t.Helper()
	b := make([]byte, n)
	if _, err := io.ReadFull(v, b); err != nil {
		v.t.Fatalf("vnc: %v", err)
	}
	return b
}

func (v *vnc) write(b ...byte) {
	v.t.Helper()
	if err := v.c.Write(b); err != nil {
		v.t.Fatalf("vnc: %v", err)
	}
}

// openVNC goes through the handshake as far as the size of the screen.
func (a *api) openVNC(link string) *vnc {
	a.t.Helper()
	c, err := a.dialLink(link)
	if err != nil {
		a.t.Fatal(err)
	}
	a.t.Cleanup(func() { c.Close(ws.CloseNormal, "") })
	v := &vnc{t: a.t, c: c}
	if got := string(v.read(12)); got != "RFB 003.008\n" {
		a.t.Fatalf("the server speaks %q", got)
	}
	v.write([]byte("RFB 003.008\n")...)
	if types := v.read(int(v.read(1)[0])); !bytes.Contains(types, []byte{1}) {
		a.t.Fatalf("security types %v", types)
	}
	v.write(1)
	if res := v.read(4); !bytes.Equal(res, make([]byte, 4)) {
		a.t.Fatalf("security result %v", res)
	}
	v.write(1)
	init := v.read(24)
	v.read(int(binary.BigEndian.Uint32(init[20:])))
	if w, h := binary.BigEndian.Uint16(init), binary.BigEndian.Uint16(init[2:]); w != 640 || h != 480 {
		a.t.Fatalf("a screen of %dx%d", w, h)
	}
	return v
}

// use moves the mouse to 200, 100, types a key, and asks for the top left pixel,
// whose arrival says that the server has read all of it.
func (v *vnc) use() {
	v.t.Helper()
	v.write(5, 0, 0, 200, 0, 100)
	v.write(4, 1, 0, 0, 0, 0, 0, 'a', 4, 0, 0, 0, 0, 0, 0, 'a')
	v.write(3, 0, 0, 0, 0, 0, 0, 1, 0, 1)
	if head := v.read(4); head[0] != 0 {
		v.t.Fatalf("the server sent message %d, not a picture", head[0])
	}
	if rect := v.read(12); binary.BigEndian.Uint32(rect[8:]) != 0 {
		v.t.Fatalf("encoding %v, not raw", rect[8:])
	}
	v.read(4)
}

func (v *vnc) wantRevoked() {
	v.t.Helper()
	start := time.Now()
	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, v); done <- err }()
	select {
	case err := <-done:
		var bye *ws.CloseError
		if !errors.As(err, &bye) || bye.Code != ws.ClosePolicy || bye.Reason != "the link was revoked" {
			v.t.Fatalf("closed with %v", err)
		}
	case <-time.After(10 * time.Second): // well before the check every 30 s
		v.t.Fatal("still connected")
	}
	v.t.Logf("closed after %s", time.Since(start).Round(time.Millisecond))
}

// The whole way, with a real X and VNC server in place of the template's: an
// agent uses the desktop, somebody watches it with a link and can't touch it,
// and the links end when they are revoked or their sandbox goes.
func TestDesktop(t *testing.T) {
	display := startDesktop(t)
	_, c := start(t, app.Config{})
	id := createDesktop(t, c, display)

	var st proto.DesktopStatus
	if code := c.do("GET", "/v1/sandboxes/"+id+"/desktop/status", nil, &st); code != 200 || !st.Running || !st.Viewer || st.Width != 640 || st.Height != 480 {
		t.Fatalf("status: %d %+v", code, st)
	}
	code, img := c.doBody("GET", "/v1/sandboxes/"+id+"/desktop/screenshot", nil)
	if p, err := png.Decode(bytes.NewReader(img)); code != 200 || err != nil || p.Bounds().Dx() != 640 {
		t.Fatalf("screenshot: %d %v", code, err)
	}
	x, y := 30, 40
	home := proto.Point{X: x, Y: y}
	if at := c.act(id, proto.DesktopAction{Action: proto.DesktopClick, X: &x, Y: &y}); at != home {
		t.Fatalf("click: the mouse is at %v", at)
	}
	where := proto.DesktopAction{Action: proto.DesktopCursorPosition}

	view := c.openVNC(c.desktopLink(id, true))
	view.use()
	if at := c.act(id, where); at != home {
		t.Errorf("somebody who may only look moved the mouse to %v", at)
	}
	link := c.desktopLink(id, false)
	control := c.openVNC(link)
	control.use()
	if at, want := c.act(id, where), (proto.Point{X: 200, Y: 100}); at != want {
		t.Errorf("a link that controls left the mouse at %v, want %v", at, want)
	}

	if code := c.do("DELETE", "/v1/sandboxes/"+id+"/desktop/stream", nil, nil); code != 204 {
		t.Fatalf("revoke: %d", code)
	}
	view.wantRevoked()
	control.wantRevoked()
	var se *ws.StatusError
	if _, err := c.dialLink(link); !errors.As(err, &se) || se.Response.StatusCode != http.StatusUnauthorized {
		t.Errorf("a revoked link: %v", err)
	}

	last := c.openVNC(c.desktopLink(id, true))
	if code := c.do("DELETE", "/v1/sandboxes/"+id, nil, nil); code != 204 {
		t.Fatalf("delete: %d", code)
	}
	last.wantGone()
}

// wantGone is wantRevoked for a sandbox that was deleted: its own end of the
// connection may be the first to go.
func (v *vnc) wantGone() {
	v.t.Helper()
	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, v); done <- err }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		v.t.Fatal("still connected to a deleted sandbox")
	}
}

// Links are the same on every replica, and revoking them on one closes who is
// connected through the other.
func TestDesktopLinksHA(t *testing.T) {
	display := startDesktop(t)
	for name, opts := range map[string]haOpts{"one host": {}, "network": {network: true}} {
		t.Run(name, func(t *testing.T) { testDesktopLinksHA(t, display, opts) })
	}
}

func testDesktopLinksHA(t *testing.T, display int, opts haOpts) {
	env := startHA(t, opts)
	id := createDesktop(t, env.apiA, display)
	link := env.apiA.desktopLink(id, true)
	viaA, viaB := env.apiA.openVNC(link), env.apiB.openVNC(link)
	if code := env.apiB.do("DELETE", "/v1/sandboxes/"+id+"/desktop/stream", nil, nil); code != 204 {
		t.Fatalf("revoke: %d", code)
	}
	viaA.wantRevoked()
	viaB.wantRevoked()
}

//go:build unix

package guest

import (
	"bytes"
	"errors"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/x11"
	"github.com/Danutu89/safepit/internal/x11/x11test"
)

// newDesktopGuest is an agent whose PATH has only the programs given: name and
// what the shell script does.
func newDesktopGuest(t *testing.T, env map[string]string, programs map[string]string) (*Server, *Client) {
	t.Helper()
	bin := t.TempDir()
	for name, script := range programs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if env == nil {
		env = map[string]string{}
	}
	env["PATH"] = bin
	s, err := New(Config{Root: t.TempDir(), StateDir: t.TempDir(), Env: env})
	if err != nil {
		t.Fatal(err)
	}
	if env["DISPLAY"] == "" {
		s.x11Dir = t.TempDir() // never the screens of this machine
	}
	ts := httptest.NewServer(s.ControlHandler())
	t.Cleanup(func() { s.Close(); ts.Close() })
	return s, &Client{Base: ts.URL, HTTP: ts.Client()}
}

func (c *Client) desktopStatus(t *testing.T) (st proto.DesktopStatus) {
	t.Helper()
	if err := c.do(t.Context(), http.MethodGet, "/v1/desktop/status", nil, nil, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func wantRefusal(t *testing.T, err error, code int, text string) {
	t.Helper()
	var se *StatusError
	if !errors.As(err, &se) || se.Code != code || !strings.Contains(se.Message, text) {
		t.Errorf("got %v, want %d with %q", err, code, text)
	}
}

func at(x, y int) (px, py *int) { return &x, &y }

func click(x, y int) proto.DesktopAction {
	a := proto.DesktopAction{Action: proto.DesktopClick}
	a.X, a.Y = at(x, y)
	return a
}

func TestDesktopNotThere(t *testing.T) {
	_, c := newDesktopGuest(t, nil, nil)
	if st := c.desktopStatus(t); st.Installed || st.Running || st.Width != 0 {
		t.Errorf("status %+v", st)
	}
	_, err := c.DesktopStart(t.Context())
	wantRefusal(t, err, http.StatusNotImplemented, "has no desktop")
	_, err = c.Screenshot(t.Context())
	wantRefusal(t, err, http.StatusConflict, "not running")
	_, err = c.DesktopAct(t.Context(), click(1, 1))
	wantRefusal(t, err, http.StatusConflict, "not running")
}

func TestDesktopStart(t *testing.T) {
	_, c := newDesktopGuest(t, nil, map[string]string{"desktop": `echo "no room for $1" >&2; exit 3`})
	if st := c.desktopStatus(t); !st.Installed || st.Running {
		t.Errorf("status %+v", st)
	}
	_, err := c.DesktopStart(t.Context())
	wantRefusal(t, err, http.StatusInternalServerError, "desktop failed with exit code 3: no room for start")

	s, c := newDesktopGuest(t, nil, map[string]string{"desktop": "exit 0"})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s.desktopPort = ln.Addr().(*net.TCPAddr).Port
	if st, err := c.DesktopStart(t.Context()); err != nil || !st.Viewer {
		t.Errorf("start: %+v %v", st, err)
	}
}

// Without isolation the agent must not find the screen of whoever runs it.
func TestDesktopSharedHost(t *testing.T) {
	n := x11test.Start(t, "Xvfb")
	s, err := New(Config{Root: t.TempDir(), StateDir: t.TempDir(), SharedHost: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, _, err := s.dialDisplay(t.Context()); err == nil || !strings.Contains(err.Error(), "no DISPLAY is set") {
		t.Errorf("without DISPLAY: %v", err)
	}
	s.mergeEnv(map[string]string{"DISPLAY": ":" + strconv.Itoa(n)})
	c, _, err := s.dialDisplay(t.Context())
	if err != nil {
		t.Fatalf("with DISPLAY: %v", err)
	}
	c.Close()
}

// A sandbox without a DISPLAY of its own uses the screen that answers.
func TestDesktopFindsTheScreen(t *testing.T) {
	n := x11test.Start(t, "Xvfb")
	s, c := newDesktopGuest(t, nil, nil)
	for link, to := range map[string]string{"X1": "/nowhere", "X7": filepath.Join(x11.SocketDir, "X"+strconv.Itoa(n))} {
		if err := os.Symlink(to, filepath.Join(s.x11Dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	if st := c.desktopStatus(t); !st.Running || st.Display != ":7" || st.Width != 640 || st.Height != 480 {
		t.Errorf("status %+v", st)
	}
}

func TestDesktopActions(t *testing.T) {
	n := x11test.Start(t, "Xvfb")
	opened := filepath.Join(t.TempDir(), "opened")
	_, c := newDesktopGuest(t, map[string]string{"DISPLAY": ":" + strconv.Itoa(n)}, map[string]string{
		"google-chrome": `echo "$DISPLAY $#: $1" > "` + opened + `"`,
		"setsid":        `shift; "$@"`,
	})
	img, err := c.Screenshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if p, err := png.Decode(bytes.NewReader(img)); err != nil || p.Bounds().Dx() != 640 || p.Bounds().Dy() != 480 {
		t.Fatalf("screenshot: %v", err)
	}

	move := click(10, 20)
	move.Action = proto.DesktopMove
	double := click(639, 479)
	double.Double = true
	scroll := click(5, 6)
	scroll.Action, scroll.Direction = proto.DesktopScroll, "up"
	for _, tc := range []struct {
		name string
		a    proto.DesktopAction
		want proto.Point
	}{
		{"move", move, proto.Point{X: 10, Y: 20}},
		{"cursor_position", proto.DesktopAction{Action: proto.DesktopCursorPosition}, proto.Point{X: 10, Y: 20}},
		{"double click in the corner", double, proto.Point{X: 639, Y: 479}},
		{"drag", proto.DesktopAction{Action: proto.DesktopDrag, From: &proto.Point{X: 1, Y: 1}, To: &proto.Point{X: 0, Y: 300}}, proto.Point{X: 0, Y: 300}},
		{"scroll at a point", scroll, proto.Point{X: 5, Y: 6}},
		{"scroll", proto.DesktopAction{Action: proto.DesktopScroll, Direction: "down", Amount: 100}, proto.Point{X: 5, Y: 6}},
		{"type", proto.DesktopAction{Action: proto.DesktopType, Text: `"$(id)" 'ș' \`}, proto.Point{X: 5, Y: 6}},
		{"press", proto.DesktopAction{Action: proto.DesktopPress, Keys: []string{"ctrl", "l"}}, proto.Point{X: 5, Y: 6}},
		{"open", proto.DesktopAction{Action: proto.DesktopOpen, URL: "https://x.example/?a='$(id)'&b=1"}, proto.Point{X: 5, Y: 6}},
	} {
		if got, err := c.DesktopAct(t.Context(), tc.a); err != nil || got != tc.want {
			t.Errorf("%s: the mouse is at %v, want %v; %v", tc.name, got, tc.want, err)
		}
	}
	want := ":" + strconv.Itoa(n) + " 1: https://x.example/?a='$(id)'&b=1\n"
	if b, err := os.ReadFile(opened); string(b) != want {
		t.Errorf("the browser got %q %v, want %q", b, err, want)
	}

	x, _ := at(1, 0)
	for _, tc := range []struct {
		want string
		a    proto.DesktopAction
	}{
		{"action is required", proto.DesktopAction{}},
		{"unknown action", proto.DesktopAction{Action: "sleep"}},
		{"needs x and y", proto.DesktopAction{Action: proto.DesktopClick, X: x}},
		{"640,0 is not on the screen", click(640, 0)},
		{"-1,0 is not on the screen", click(-1, 0)},
		{"button must be", proto.DesktopAction{Action: proto.DesktopClick, X: x, Y: x, Button: "4"}},
		{"is not on the screen", proto.DesktopAction{Action: proto.DesktopDrag, From: &proto.Point{X: 9, Y: 9}, To: &proto.Point{X: 9, Y: 480}}},
		{"needs from and to", proto.DesktopAction{Action: proto.DesktopDrag, From: &proto.Point{}}},
		{"needs a direction", proto.DesktopAction{Action: proto.DesktopScroll}},
		{"both x and y", proto.DesktopAction{Action: proto.DesktopScroll, Direction: "up", X: x}},
		{"amount must be", proto.DesktopAction{Action: proto.DesktopScroll, Direction: "up", Amount: 101}},
		{"needs a text", proto.DesktopAction{Action: proto.DesktopType}},
		{"can't be typed", proto.DesktopAction{Action: proto.DesktopType, Text: "\x1b"}},
		{"over 5000 characters", proto.DesktopAction{Action: proto.DesktopType, Text: strings.Repeat("ș", maxTyped+1)}},
		{"needs from 1 to 8 keys", proto.DesktopAction{Action: proto.DesktopPress}},
		{`unknown key "ctrl+l"`, proto.DesktopAction{Action: proto.DesktopPress, Keys: []string{"ctrl+l"}}},
		{"http or https", proto.DesktopAction{Action: proto.DesktopOpen, URL: "file:///etc/passwd"}},
		{"http or https", proto.DesktopAction{Action: proto.DesktopOpen, URL: "--gpu-launcher=id"}},
	} {
		_, err := c.DesktopAct(t.Context(), tc.a)
		wantRefusal(t, err, http.StatusBadRequest, tc.want)
	}
	// Nothing of what was refused has moved the mouse.
	if got, err := c.DesktopAct(t.Context(), proto.DesktopAction{Action: proto.DesktopCursorPosition}); err != nil || got != (proto.Point{X: 5, Y: 6}) {
		t.Errorf("the mouse is at %v %v", got, err)
	}
}

// Actions take turns.
func TestDesktopActionsTakeTurns(t *testing.T) {
	n := x11test.Start(t, "Xvfb")
	s, c := newDesktopGuest(t, map[string]string{"DISPLAY": ":" + strconv.Itoa(n)}, nil)
	s.desktopInput <- struct{}{} // an action is under way
	done := make(chan error, 1)
	go func() {
		_, err := c.DesktopAct(t.Context(), click(3, 4))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("a click during another action: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	<-s.desktopInput
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

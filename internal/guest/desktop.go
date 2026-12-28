package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"net"
	"net/http"
	"net/url"
	"os/user"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/x11"
)

// The desktop of a sandbox: starting it, seeing it, and using its mouse and
// keyboard. The template brings the desktop and the program that starts it
// (proto.DesktopCommand); the agent talks to its X server by itself.

const (
	// desktopStartTimeout is above what the program itself waits for.
	desktopStartTimeout = 60 * time.Second
	// maxTyped bounds one text, at 10 ms a character: 50 s.
	maxTyped = 5000
	// maxScroll bounds the steps of one scroll.
	maxScroll = 100
	// maxKeys bounds the keys pressed together.
	maxKeys = 8
	// maxURL bounds what the browser is asked to open.
	maxURL = 8 << 10
	// inputPause is what a window manager or a page needs to notice a move of
	// the mouse before the next one, and stays within a double click.
	inputPause = 20 * time.Millisecond
	// firstDisplay is the display of the templates.
	firstDisplay = 1
)

// browsers are the programs that open a page, the first one found.
var browsers = []string{"google-chrome", "chromium", "chromium-browser", "firefox", "xdg-open"}

var mouseButtons = map[string]byte{"": 1, "left": 1, "middle": 2, "right": 3}

var wheelButtons = map[string]byte{"up": 4, "down": 5, "left": 6, "right": 7}

// desktopError is a failure with the status it is answered with.
type desktopError struct {
	code int
	msg  string
}

func (e *desktopError) Error() string { return e.msg }

func badAction(format string, a ...any) error {
	return &desktopError{http.StatusBadRequest, fmt.Sprintf(format, a...)}
}

var errNoDesktop = &desktopError{http.StatusNotImplemented, "this sandbox has no desktop: create one from the template desktop or t3os"}

func writeDesktopErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	if de := (*desktopError)(nil); errors.As(err, &de) {
		code = de.code
	}
	writeErr(w, code, err.Error())
}

func (s *Server) desktopRoutes(mux *http.ServeMux) {
	handle := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.active(h)) }
	handle("GET /v1/desktop/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.desktopStatus(r.Context()))
	})
	handle("POST /v1/desktop/start", s.desktopRun("start"))
	handle("POST /v1/desktop/stop", s.desktopRun("stop"))
	handle("GET /v1/desktop/screenshot", s.handleScreenshot)
	handle("POST /v1/desktop/action", s.handleDesktopAction)
}

// dialDisplay connects to the screen: the one of the sandbox's own DISPLAY, or
// the first that answers, :1 before the others.
func (s *Server) dialDisplay(ctx context.Context) (c *x11.Conn, display string, err error) {
	if display = s.snapshotEnv()["DISPLAY"]; display != "" {
		n, err := x11.Number(display)
		if err != nil {
			return nil, display, &desktopError{http.StatusConflict, err.Error()}
		}
		c, err = x11.Dial(ctx, s.x11Dir, n)
		if err != nil {
			return nil, display, notRunning(display)
		}
		return c, display, nil
	}
	display = ":" + strconv.Itoa(firstDisplay)
	// Without isolation the screens are those of whoever runs the server: only
	// one that the sandbox was told about.
	if s.cfg.SharedHost {
		return nil, "", &desktopError{http.StatusConflict, "no DISPLAY is set in this sandbox; without isolation the screens of the machine are not searched"}
	}
	for _, n := range x11.Displays(s.x11Dir, firstDisplay) {
		if c, err := x11.Dial(ctx, s.x11Dir, n); err == nil {
			return c, ":" + strconv.Itoa(n), nil
		}
	}
	return nil, display, notRunning(display)
}

func notRunning(display string) error {
	return &desktopError{http.StatusConflict, "the desktop is not running (display " + display + "); start it first"}
}

func (s *Server) desktopStatus(ctx context.Context) proto.DesktopStatus {
	var st proto.DesktopStatus
	c, _, err := s.buildCmd(nil, proto.ExecRequest{Cmd: []string{proto.DesktopCommand}, User: s.desktopUser()})
	st.Installed = err == nil && c.Err == nil
	var x *x11.Conn
	if x, st.Display, err = s.dialDisplay(ctx); err == nil {
		st.Running = true
		st.Width, st.Height = x.Size()
		x.Close()
	}
	d := net.Dialer{Timeout: time.Second}
	if v, err := d.DialContext(ctx, "tcp", net.JoinHostPort(s.cfg.PreviewHost, strconv.Itoa(s.desktopPort))); err == nil {
		st.Viewer = true
		v.Close()
	}
	return st
}

// desktopUser is who the desktop belongs to, "" for the agent's own user.
func (s *Server) desktopUser() string {
	if s.cfg.SwitchUser {
		if _, err := user.Lookup(proto.DesktopUser); err == nil {
			return proto.DesktopUser
		}
	}
	return ""
}

// desktopRun runs the program that starts or stops the desktop.
func (s *Server) desktopRun(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.desktopExec(r.Context(), desktopStartTimeout, proto.DesktopCommand, action); err != nil {
			writeDesktopErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.desktopStatus(r.Context()))
	}
}

// desktopExec runs a command as the user of the desktop and waits for it.
func (s *Server) desktopExec(ctx context.Context, limit time.Duration, argv ...string) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req := proto.ExecRequest{Cmd: argv, User: s.desktopUser()}
	if x, display, err := s.dialDisplay(ctx); err == nil {
		x.Close()
		req.Env = map[string]string{"DISPLAY": display}
	}
	c, _, err := s.buildCmd(ctx, req)
	if err != nil {
		return err
	}
	if c.Err != nil && argv[0] == proto.DesktopCommand {
		return errNoDesktop
	}
	var out limitedBuffer
	out.max = 4 << 10
	c.Stderr = &out
	code, timedOut, msg := exitInfo(s.run(ctx, c))
	switch {
	case timedOut:
		return &desktopError{http.StatusGatewayTimeout, fmt.Sprintf("%s: not done after %s", strings.Join(argv, " "), limit)}
	case msg != "":
		return errors.New(argv[0] + ": " + msg)
	case code != 0:
		return fmt.Errorf("%s failed with exit code %d: %s", argv[0], code, strings.TrimSpace(strings.ToValidUTF8(out.buf.String(), "\uFFFD")))
	}
	return nil
}

func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request) {
	c, _, err := s.dialDisplay(r.Context())
	if err != nil {
		writeDesktopErr(w, err)
		return
	}
	defer c.Close()
	img, err := c.Screenshot()
	if err != nil {
		writeDesktopErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_ = png.Encode(w, img)
}

func (s *Server) handleDesktopAction(w http.ResponseWriter, r *http.Request) {
	var a proto.DesktopAction
	if !decodeJSON(w, r, &a) {
		return
	}
	at, err := s.desktopAct(r.Context(), a)
	if err != nil {
		writeDesktopErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, at)
}

// desktopAct does one action and returns where the mouse is after it. Actions
// take turns: two of them at once would mix their keys and buttons.
func (s *Server) desktopAct(ctx context.Context, a proto.DesktopAction) (at proto.Point, err error) {
	do, err := prepareAction(a)
	if err != nil {
		return at, err
	}
	select {
	case s.desktopInput <- struct{}{}:
		defer func() { <-s.desktopInput }()
	case <-ctx.Done():
		return at, ctx.Err()
	}
	c, _, err := s.dialDisplay(ctx)
	if err != nil {
		return at, err
	}
	defer c.Close()
	if do == nil {
		err = s.openPage(ctx, a.URL)
	} else {
		err = do(ctx, c)
	}
	if err != nil {
		return at, err
	}
	at.X, at.Y, err = c.Pointer()
	return at, err
}

// prepareAction checks everything about a that doesn't need the screen, before
// anything happens on it. nil stands for opening a page, which is not input.
func prepareAction(a proto.DesktopAction) (func(context.Context, *x11.Conn) error, error) {
	button, ok := mouseButtons[a.Button]
	if !ok {
		return nil, badAction("button must be left, right or middle")
	}
	switch a.Action {
	case proto.DesktopCursorPosition:
		return func(context.Context, *x11.Conn) error { return nil }, nil
	case proto.DesktopMove, proto.DesktopClick:
		if a.X == nil || a.Y == nil {
			return nil, badAction("%s needs x and y", a.Action)
		}
		clicks := 0
		if a.Action == proto.DesktopClick {
			clicks = 1
			if a.Double {
				clicks = 2
			}
		}
		return func(_ context.Context, c *x11.Conn) error {
			if err := moveTo(c, proto.Point{X: *a.X, Y: *a.Y}); err != nil {
				return err
			}
			return clickAt(c, button, clicks)
		}, nil
	case proto.DesktopScroll:
		wheel, ok := wheelButtons[a.Direction]
		switch {
		case !ok:
			return nil, badAction("scroll needs a direction: up, down, left or right")
		case (a.X == nil) != (a.Y == nil):
			return nil, badAction("scroll takes both x and y, or neither")
		case a.Amount == 0:
			a.Amount = 3
		case a.Amount < 0 || a.Amount > maxScroll:
			return nil, badAction("amount must be from 1 to %d", maxScroll)
		}
		return func(_ context.Context, c *x11.Conn) error {
			if a.X != nil {
				if err := moveTo(c, proto.Point{X: *a.X, Y: *a.Y}); err != nil {
					return err
				}
			}
			return clickAt(c, wheel, a.Amount)
		}, nil
	case proto.DesktopDrag:
		if a.From == nil || a.To == nil {
			return nil, badAction("drag needs from and to")
		}
		return func(_ context.Context, c *x11.Conn) error { return drag(c, button, *a.From, *a.To) }, nil
	case proto.DesktopType:
		if a.Text == "" {
			return nil, badAction("type needs a text")
		}
		if utf8.RuneCountInString(a.Text) > maxTyped {
			return nil, badAction("text is over %d characters; send it in parts, or write it to a file", maxTyped)
		}
		if err := x11.CheckText(a.Text); err != nil {
			return nil, badAction("text: %v; use press for keys", err)
		}
		return func(ctx context.Context, c *x11.Conn) error { return c.Type(ctx, a.Text) }, nil
	case proto.DesktopPress:
		if len(a.Keys) == 0 || len(a.Keys) > maxKeys {
			return nil, badAction("press needs from 1 to %d keys", maxKeys)
		}
		syms := make([]uint32, len(a.Keys))
		for i, k := range a.Keys {
			var err error
			if syms[i], err = x11.Keysym(k); err != nil {
				return nil, badAction("%v", err)
			}
		}
		return func(_ context.Context, c *x11.Conn) error { return c.Press(syms) }, nil
	case proto.DesktopOpen:
		// Only pages: a browser runs as the user and would show any file too.
		u, err := url.Parse(a.URL)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || len(a.URL) > maxURL {
			return nil, badAction("open needs an http or https url")
		}
		return nil, nil
	case "":
		return nil, badAction("action is required")
	}
	return nil, badAction("unknown action %q", a.Action)
}

func onScreen(c *x11.Conn, p proto.Point) error {
	if w, h := c.Size(); p.X < 0 || p.Y < 0 || p.X >= w || p.Y >= h {
		return badAction("%d,%d is not on the screen, which has %dx%d pixels", p.X, p.Y, w, h)
	}
	return nil
}

func moveTo(c *x11.Conn, p proto.Point) error {
	if err := onScreen(c, p); err != nil {
		return err
	}
	return errors.Join(c.Move(p.X, p.Y), c.Sync())
}

func clickAt(c *x11.Conn, button byte, times int) error {
	for i := range times {
		if i > 0 {
			time.Sleep(inputPause)
		}
		if err := errors.Join(c.Button(button, true), c.Button(button, false), c.Sync()); err != nil {
			return err
		}
	}
	return nil
}

func drag(c *x11.Conn, button byte, from, to proto.Point) (err error) {
	if err := onScreen(c, to); err != nil {
		return err
	}
	if err := moveTo(c, from); err != nil {
		return err
	}
	// Whatever happens, the button doesn't stay down.
	defer func() { err = errors.Join(err, c.Button(button, false), c.Sync()) }()
	if err := c.Button(button, true); err != nil {
		return err
	}
	// A window manager starts a drag at the first move and follows from the
	// next; a page takes a drop only after a few moves over its target.
	const steps = 10
	for i := 1; i <= steps+2; i++ {
		time.Sleep(inputPause)
		k := min(i, steps)
		p := proto.Point{X: from.X + (to.X-from.X)*k/steps, Y: from.Y + (to.Y-from.Y)*k/steps}
		if i == steps+1 { // one pixel off and back, or there is no motion
			p.X = max(p.X-1, 0)
		}
		if err := moveTo(c, p); err != nil {
			return err
		}
	}
	time.Sleep(inputPause)
	return nil
}

// openPage starts the browser, or asks the one that runs, and doesn't wait for
// it. It is not a background process of the agent: one left open must not keep
// the sandbox awake.
func (s *Server) openPage(ctx context.Context, page string) error {
	for _, b := range browsers {
		c, _, err := s.buildCmd(nil, proto.ExecRequest{Cmd: []string{b}, User: s.desktopUser()})
		if err != nil {
			return err
		}
		if c.Err == nil {
			return s.desktopExec(ctx, desktopStartTimeout, "setsid", "-f", c.Path, page)
		}
	}
	return &desktopError{http.StatusNotImplemented, "this sandbox has no browser"}
}

// ---- client ----

// maxScreenshot bounds the picture a client reads: the sandbox makes it.
const maxScreenshot = 32 << 20

// DesktopStart starts the desktop, if it is not running.
func (c *Client) DesktopStart(ctx context.Context) (st proto.DesktopStatus, err error) {
	err = c.do(ctx, http.MethodPost, "/v1/desktop/start", nil, nil, &st)
	return st, err
}

// DesktopAct does one action on the desktop and returns where the mouse is.
func (c *Client) DesktopAct(ctx context.Context, a proto.DesktopAction) (at proto.Point, err error) {
	b, err := json.Marshal(a)
	if err != nil {
		return at, err
	}
	err = c.do(ctx, http.MethodPost, "/v1/desktop/action", nil, bytes.NewReader(b), &at)
	return at, err
}

// Screenshot returns the screen of the desktop as a PNG.
func (c *Client) Screenshot(ctx context.Context) (img []byte, err error) {
	limited := *c
	if limited.MaxResponse == 0 || limited.MaxResponse > maxScreenshot {
		limited.MaxResponse = maxScreenshot
	}
	err = limited.do(ctx, http.MethodGet, "/v1/desktop/screenshot", nil, nil, &img)
	return img, err
}

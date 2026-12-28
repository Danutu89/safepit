package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The desktop of a sandbox over REST and MCP. The guest-agent does the work;
// desktop_stream.go has the links that show it to people.

const oldDesktopGuest = "this sandbox can't be controlled from here: its template was built with an older guest-agent; rebuild the template"

// guestDesktop passes a request on to the guest-agent.
func (s *Server) guestDesktop(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sb, nc, err := s.loadSandbox(r)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if like, ok := guestBodies["/v1/desktop/"+op]; ok {
			if err := checkBody(r, like); err != nil {
				s.writeErr(w, r, err)
				return
			}
		}
		s.proxyEdited(w, r, nc, "/internal/v1/sandboxes/"+sb.ID+"/guest/v1/desktop/"+op, nil, func(resp *http.Response) error {
			// The guest-agent says why in JSON; this is the mux of an older one.
			if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
				return &apiError{code: http.StatusNotImplemented, msg: oldDesktopGuest}
			}
			return nil
		})
	}
}

// ---- MCP ----

func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func choice(desc string, of ...string) map[string]any {
	return map[string]any{"type": "string", "enum": of, "description": desc}
}

// desktopTools act on the desktop as somebody in front of it would. Like exec
// they reach only what the sandbox may: there is none for the links that show
// the desktop to others.
var desktopTools = []mcpTool{
	{
		Name: "desktop_screenshot",
		Description: "See the desktop of the sandbox, as a PNG. The other desktop tools use the pixels of this picture. " +
			"Only sandboxes from a template with a desktop (desktop, t3os) have one; it starts at the first call of any desktop tool.",
		InputSchema: strictObj(map[string]any{}),
		Annotations: map[string]bool{"readOnlyHint": true},
	},
	{
		Name:        "desktop_click",
		Description: "Move the mouse to x, y on the desktop and click.",
		InputSchema: strictObj(map[string]any{
			"x": integer("Pixels from the left"), "y": integer("Pixels from the top"),
			"button": choice("Default: left", "left", "right", "middle"),
			"double": map[string]any{"type": "boolean", "description": "Double click"},
		}, "x", "y"),
	},
	{
		Name:        "desktop_type",
		Description: "Type text into the window that has the focus, any characters. A line break is the Enter key, so it can send a form.",
		InputSchema: strictObj(map[string]any{"text": str("Text to type, at most 5000 characters")}, "text"),
	},
	{
		Name:        "desktop_press",
		Description: `Press keys together, for example ["ctrl", "l"] or ["enter"].`,
		InputSchema: strictObj(map[string]any{"keys": map[string]any{
			"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "maxItems": 8,
			"description": "Each is one character or a name: ctrl, shift, alt, super, enter, tab, escape, backspace, delete, up, pagedown, f5",
		}}, "keys"),
	},
	{
		Name:        "desktop_scroll",
		Description: "Turn the mouse wheel, at x, y if given.",
		InputSchema: strictObj(map[string]any{
			"direction": choice("Where to", "up", "down", "left", "right"),
			"amount":    integer("Steps of the wheel, 1 to 100 (default: 3)"),
			"x":         integer("Pixels from the left"), "y": integer("Pixels from the top"),
		}, "direction"),
	},
	{
		Name:        "desktop_open",
		Description: "Open a web page in the browser on the desktop. It returns before the page has loaded.",
		InputSchema: strictObj(map[string]any{"url": str("An http or https URL")}, "url"),
	},
}

var desktopActions = map[string]string{
	"desktop_click":  proto.DesktopClick,
	"desktop_type":   proto.DesktopType,
	"desktop_press":  proto.DesktopPress,
	"desktop_scroll": proto.DesktopScroll,
	"desktop_open":   proto.DesktopOpen,
}

// mcpContent is one part of what a tool answers.
type mcpContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

// MarshalJSON keeps the text of a part that is text, also when it is empty.
func (c mcpContent) MarshalJSON() ([]byte, error) {
	if c.Type == "text" {
		return json.Marshal(map[string]string{"type": c.Type, "text": c.Text})
	}
	type plain mcpContent
	return json.Marshal(plain(c))
}

func textContent(text string) []mcpContent { return []mcpContent{{Type: "text", Text: text}} }

// toolOf runs one of mcpTools in sb.
func (s *Server) toolOf(r *http.Request, sb store.Sandbox, nc *nodeConn, name string, raw json.RawMessage) ([]mcpContent, bool) {
	if strings.HasPrefix(name, "desktop_") {
		return s.desktopTool(r, sb, nc, name, raw)
	}
	if name == "request_access" { // mcp_access.go
		text, failed := s.requestAccessTool(r, sb, raw)
		return textContent(text), failed
	}
	start := time.Now()
	text, failed := s.sandboxTool(r, sb, nc, name, raw)
	if name == "exec" {
		text = s.withBlockedNote(r.Context(), sb, nc, raw, text, time.Since(start))
	}
	return textContent(text), failed
}

// desktopTool runs one of desktopTools. A desktop that isn't running is started
// first: an agent has no other tool for that.
func (s *Server) desktopTool(r *http.Request, sb store.Sandbox, nc *nodeConn, name string, raw json.RawMessage) ([]mcpContent, bool) {
	var a proto.DesktopAction
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return textContent("invalid arguments: " + err.Error()), true
		}
	}
	a.Action = desktopActions[name]
	ctx, gc := r.Context(), s.guestClient(nc, sb.ID)
	var img []byte
	var at proto.Point
	do := func() (err error) {
		if name == "desktop_screenshot" {
			img, err = gc.Screenshot(ctx)
		} else {
			at, err = gc.DesktopAct(ctx, a)
		}
		return err
	}
	err := do()
	var se *guest.StatusError
	if errors.As(err, &se) && se.Code == http.StatusConflict {
		if _, err = gc.DesktopStart(ctx); err == nil {
			err = do()
		}
	}
	switch {
	case errors.As(err, &se) && se.Code == http.StatusNotFound:
		return textContent(oldDesktopGuest), true
	case err != nil:
		return textContent(guestErr(ctx, nc, err)), true
	case name == "desktop_screenshot":
		if !bytes.HasPrefix(img, []byte("\x89PNG\r\n\x1a\n")) {
			return textContent("the sandbox sent no picture"), true
		}
		return []mcpContent{{Type: "image", Data: base64.StdEncoding.EncodeToString(img), MIMEType: "image/png"}}, false
	case name == "desktop_open":
		return textContent("opened; it may still be loading"), false
	}
	return textContent(fmt.Sprintf("done; the mouse is at %d, %d", at.X, at.Y)), false
}

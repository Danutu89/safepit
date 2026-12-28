package proto

import "time"

// The contract with the templates that have a desktop (desktop, t3os): the
// program that starts it, the user it belongs to, and the port of the web page
// that shows it.
const (
	DesktopCommand = "desktop"
	DesktopUser    = "dev"
	DesktopPort    = 6080
)

// DesktopStatus is the answer of GET /v1/sandboxes/{id}/desktop/status, and of
// start and stop.
type DesktopStatus struct {
	// Installed says that the sandbox has a desktop to start.
	Installed bool `json:"installed"`
	// Running says that there is a screen: screenshots and actions work.
	Running bool `json:"running"`
	// Viewer says that the web page of the desktop answers: links work.
	Viewer  bool   `json:"viewer"`
	Display string `json:"display,omitempty"`
	Width   int    `json:"width,omitempty"`
	Height  int    `json:"height,omitempty"`
}

// What a DesktopAction can do.
const (
	DesktopClick          = "click"
	DesktopMove           = "move"
	DesktopDrag           = "drag"
	DesktopScroll         = "scroll"
	DesktopType           = "type"
	DesktopPress          = "press"
	DesktopOpen           = "open"
	DesktopCursorPosition = "cursor_position"
)

// Point is a pixel of the screen, from its top left corner.
type Point struct {
	X int `json:"x"`
	Y int `json:"y"`
}

// DesktopAction is one use of the mouse or the keyboard, the body of POST
// /v1/sandboxes/{id}/desktop/action. Each action takes only the fields named
// with it.
type DesktopAction struct {
	Action string `json:"action"`
	// X and Y: click, move and, if the mouse is to be moved first, scroll.
	X *int `json:"x,omitempty"`
	Y *int `json:"y,omitempty"`
	// Button is "left" (the default), "right" or "middle": click, drag.
	Button string `json:"button,omitempty"`
	Double bool   `json:"double,omitempty"` // click
	From   *Point `json:"from,omitempty"`   // drag
	To     *Point `json:"to,omitempty"`     // drag
	// Direction is "up", "down", "left" or "right": scroll.
	Direction string `json:"direction,omitempty"`
	// Amount is how many steps of the wheel, 3 if it is 0: scroll.
	Amount int `json:"amount,omitempty"`
	// Text is typed as it is; a line break is the Enter key: type.
	Text string `json:"text,omitempty"`
	// Keys are pressed together, like ["ctrl", "l"]: press.
	Keys []string `json:"keys,omitempty"`
	URL  string   `json:"url,omitempty"` // open
}

// DesktopStreamRequest asks for a link to the desktop, the body of POST
// /v1/sandboxes/{id}/desktop/stream.
type DesktopStreamRequest struct {
	// ViewOnly is true if it is left out: who has the link sees the desktop and
	// can't use it.
	ViewOnly *bool `json:"view_only,omitempty"`
	// TTLSec is how long the link works, 3600 if it is 0.
	TTLSec int `json:"ttl_sec,omitempty"`
}

// The lifetime of a link to a desktop, in seconds.
const (
	MinDesktopStreamTTL     = 60
	MaxDesktopStreamTTL     = 86400
	DefaultDesktopStreamTTL = 3600
)

// DesktopStream is a link to the desktop. Who has it needs nothing else.
type DesktopStream struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
	ViewOnly  bool      `json:"view_only"`
}

package proto

import "time"

// BrowserTokenPrefix begins a token of a browser. With a region it goes on with
// that, as an API key does.
const BrowserTokenPrefix = "spb_"

// BrowserTerminalProtocol is the subprotocol that a page asks for beside its
// token: new WebSocket(url, [BrowserTerminalProtocol, token]).
const BrowserTerminalProtocol = "safepit.terminal"

// What a browser token is for.
const (
	BrowserTerminal  = "terminal"
	BrowserReadFile  = "read_file"
	BrowserWriteFile = "write_file"
)

// BrowserTokenRequest is the body of POST /admin/v1/owners/{owner}/browser-tokens.
type BrowserTokenRequest struct {
	SandboxID string `json:"sandbox_id" doc:"The one sandbox that it opens"`
	Person    string `json:"person" doc:"Your id of who gets it, by which you take it back: 1 to 128 letters, digits, '.', '_', ':', '@' and '-', beginning with a letter or a digit"`
	Action    string `json:"action" doc:"terminal, read_file or write_file"`
	Path      string `json:"path,omitempty" doc:"The one file, for read_file and write_file"`
}

// BrowserToken is its answer, the only one with the token.
type BrowserToken struct {
	Token     string    `json:"token" doc:"Works once. For terminal the second subprotocol of the WebSocket, after safepit.terminal; for a file the bearer token"`
	URL       string    `json:"url" doc:"What to open with it: wss for terminal, else https, with GET for read_file and PUT for write_file"`
	ExpiresAt time.Time `json:"expires_at" doc:"Until when it can be used"`
}

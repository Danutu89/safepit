package proto

import (
	"encoding/base64"
	"encoding/json"
	"time"
)

// Kinds of ClientInfo.
const (
	ClientMCP   = "mcp"
	ClientCLI   = "cli"
	ClientSDK   = "sdk"
	ClientOther = "other"
)

// ClientInfo is the program behind a request, by its own words.
type ClientInfo struct {
	Kind    string `json:"kind" enum:"mcp,cli,sdk,other"`
	Name    string `json:"name,omitempty" doc:"As the client says: not checked"`
	Version string `json:"version,omitempty"`
}

// KeyUse is the last use of an API key.
type KeyUse struct {
	At     time.Time   `json:"at" doc:"Up to a minute old"`
	Client *ClientInfo `json:"client,omitempty"`
}

// Types of KeyActivity.
const (
	ActivityLogin    = "login"
	ActivityConnect  = "connect"
	ActivityToolCall = "tool_call"
)

// LoginMark ends the User-Agent of sp while it logs in, after the name and the
// version.
const LoginMark = " (login)"

// KeyActivity is one thing that an API key was used for.
type KeyActivity struct {
	ID        string      `json:"id"`
	Type      string      `json:"type" enum:"login,connect,tool_call" doc:"login: sp login took the key. connect: an MCP client opened a session, which not every client does. tool_call: one called a tool, which has ended"`
	At        time.Time   `json:"at"`
	OK        bool        `json:"ok" doc:"false: the tool answered with an error. For exec also a command that failed"`
	Tool      string      `json:"tool,omitempty"`
	SandboxID string      `json:"sandbox_id,omitempty" doc:"As the call named it, or the one that create_sandbox made"`
	TokenID   string      `json:"token_id,omitempty" doc:"The token for one sandbox that it came with, made with this key"`
	Client    *ClientInfo `json:"client,omitempty"`
}

// ExecBy is who ran a command.
type ExecBy struct {
	KeyID  string      `json:"key_id,omitempty" doc:"Not there for one that came through the admin API"`
	Client *ClientInfo `json:"client,omitempty"`
	Actor  string      `json:"actor,omitempty" doc:"X-Safepit-Actor of a request through the admin API"`
}

// HeaderBy carries an ExecBy from the gateway to a node with
// NodeFeatureAttribution, which keeps it from the sandbox.
const HeaderBy = "X-Safepit-By"

// maxBy bounds HeaderBy; the gateway cuts the names long before.
const maxBy = 8 << 10

// Header is b as HeaderBy has it.
func (b ExecBy) Header() string {
	j, _ := json.Marshal(b) // it is all strings
	return base64.RawURLEncoding.EncodeToString(j)
}

// ParseExecBy reads HeaderBy; nil when it makes no sense.
func ParseExecBy(v string) *ExecBy {
	if v == "" || len(v) > maxBy {
		return nil
	}
	j, err := base64.RawURLEncoding.DecodeString(v)
	var b ExecBy
	if err != nil || json.Unmarshal(j, &b) != nil {
		return nil
	}
	return &b
}

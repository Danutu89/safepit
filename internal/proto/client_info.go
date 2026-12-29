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

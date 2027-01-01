package gateway

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Who uses a key: the program that a request says it comes from. It may lie, so
// nothing is decided by it; it is only shown, as the last use of the key and in
// the exec history.

const (
	// keyTouch is how old the last use on record of a key may be.
	keyTouch = time.Minute
	// maxClientName is in characters, for the name and for the version.
	maxClientName = 100
	// mcpClientKeyLabel keeps this key apart from the others made from the same
	// secret.
	mcpClientKeyLabel = "sp mcp client v1"
	// headerMCPSession carries what a client of the older MCP protocols said
	// of itself in "initialize", which it doesn't repeat.
	headerMCPSession = "Mcp-Session-Id"
)

// ownClients are the names in the User-Agent of what is in this repository.
var ownClients = map[string]string{"sp": proto.ClientCLI, "safepit-sdk-ts": proto.ClientSDK, "safepit-sdk-py": proto.ClientSDK}

// clientOf is the first product that a User-Agent names, or nil.
func clientOf(userAgent string) *proto.ClientInfo {
	first, _, _ := strings.Cut(strings.TrimSpace(userAgent), " ")
	name, version, _ := strings.Cut(first, "/")
	if name = clientText(name); name == "" || name[0] == '(' {
		return nil
	}
	return &proto.ClientInfo{Kind: cmp.Or(ownClients[name], proto.ClientOther), Name: name, Version: clientText(version)}
}

// clientText is s without what can't be printed, and not too long.
func clientText(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) {
			continue
		}
		if n++; n > maxClientName {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// mcpClient reads the clientInfo of an MCP request; nil when it has no name.
func mcpClient(raw json.RawMessage) *proto.ClientInfo {
	var c struct{ Name, Version string }
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	if c.Name = clientText(c.Name); c.Name == "" {
		return nil
	}
	return &proto.ClientInfo{Kind: proto.ClientMCP, Name: c.Name, Version: clientText(c.Version)}
}

// mcpSession is c as a session id. The client sends it back with every request,
// so that no replica has to remember it.
func (s *Server) mcpSession(c *proto.ClientInfo) string {
	j, _ := json.Marshal(c) // it is all strings
	body := base64.RawURLEncoding.EncodeToString(j)
	return body + "." + s.mcpSessionSign(body)
}

func (s *Server) mcpSessionSign(body string) string {
	mac := hmac.New(sha256.New, []byte(s.mcpClientKey))
	mac.Write([]byte(body))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// inMCPSession is the client in a session id that this server gave; nil for any
// other one, which is no error.
func (s *Server) inMCPSession(id string) *proto.ClientInfo {
	body, sign, _ := strings.Cut(id, ".")
	if !hmac.Equal([]byte(sign), []byte(s.mcpSessionSign(body))) {
		return nil
	}
	var c proto.ClientInfo
	if j, err := base64.RawURLEncoding.DecodeString(body); err != nil || json.Unmarshal(j, &c) != nil {
		return nil
	}
	return &c
}

// fromMCP is r with the client that an MCP request names, and notes the use of
// its key. For "initialize" of the older protocols it answers with a session id.
func (s *Server) fromMCP(w http.ResponseWriter, r *http.Request, req rpcRequest, modern bool) *http.Request {
	var p struct {
		Meta       map[string]json.RawMessage `json:"_meta"`
		ClientInfo json.RawMessage            `json:"clientInfo"`
	}
	json.Unmarshal(req.Params, &p)
	client := mcpClient(p.Meta[metaClientInfo])
	switch {
	case client != nil || modern:
	case req.Method == "initialize":
		if client = mcpClient(p.ClientInfo); client != nil {
			w.Header().Set(headerMCPSession, s.mcpSession(client))
		}
	default:
		client = s.inMCPSession(r.Header.Get(headerMCPSession))
	}
	if client == nil {
		client = &proto.ClientInfo{Kind: proto.ClientMCP}
	}
	c := callerOf(r)
	c.client = client
	r = r.WithContext(context.WithValue(r.Context(), callerKey, c))
	s.used(r)
	return r
}

func isMCP(c *proto.ClientInfo) bool { return c != nil && c.Kind == proto.ClientMCP }

// used notes the use of the key of r, once in keyTouch. An MCP client doesn't wait
// for another program's turn to end: the sp that was set up with it has just used
// the key, and somebody looks whether the agent is connected. No other takes the
// turn of an MCP client, so that two in turns are not written each time.
func (s *Server) used(r *http.Request) {
	c, now := callerOf(r), time.Now().UTC()
	since := now.Add(-keyTouch)
	if isMCP(c.client) && !c.lastMCP {
		since = now
	}
	if c.admin != "" || c.lastUsed != nil && c.lastUsed.After(since) {
		return
	}
	// The requests that come meanwhile have nothing to add.
	if _, busy := s.touching.LoadOrStore(c.tokenID, true); busy {
		return
	}
	defer s.touching.Delete(c.tokenID)
	client := ""
	if c.client != nil {
		j, _ := json.Marshal(c.client) // it is all strings
		client = string(j)
	}
	if err := s.cfg.Store.TouchAPIKey(r.Context(), c.tokenID, client, now, since); err != nil && r.Context().Err() == nil {
		s.log.Warn("the last use of an API key is not recorded", "key", c.tokenID, "err", err)
	}
}

// keyUse is the last use of k, or nil.
func keyUse(k store.APIKey) *proto.KeyUse {
	if k.LastUsedAt == nil {
		return nil
	}
	return &proto.KeyUse{At: k.LastUsedAt.UTC(), Client: StoredClient(k)}
}

// StoredClient is the program that used k last, or nil.
func StoredClient(k store.APIKey) *proto.ClientInfo {
	var c proto.ClientInfo
	if k.LastClient == "" || json.Unmarshal([]byte(k.LastClient), &c) != nil {
		return nil
	}
	return &c
}

// byIn is who is behind ctx, for the exec history of a sandbox.
func byIn(ctx context.Context) proto.ExecBy {
	c, _ := ctx.Value(callerKey).(caller)
	by := proto.ExecBy{Client: c.client, Actor: c.actor}
	if c.admin == "" {
		by.KeyID = c.tokenID
	}
	return by
}

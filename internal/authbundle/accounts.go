package authbundle

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
)

// Accounts: a login that somebody else made and renews. Unlike a session (the
// rest of this package), its token never gets into a sandbox: the proxy adds it
// to the requests, and the agent finds a placeholder where it looks for its
// login.

// Account is what there is to know of one.
type Account struct {
	Token string
	// AccountID is the ChatGPT account of codex. Email and Plan are what its
	// client shows.
	AccountID, Email, Plan string
}

// Placeholder is what a sandbox has in the place of a token.
const Placeholder = "sp-proxy-managed"

// far is when the made-up logins expire: their clients must never want to renew
// them.
var far = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)

type accountAgent struct {
	name string
	// creds says where the token goes, and what the sandbox gets.
	creds func(Account) []proto.Credential
}

var accountAgents = []accountAgent{
	{"agy", func(a Account) []proto.Credential {
		hosts, _ := egress.Preset("agy-sub")
		hosts = slices.DeleteFunc(hosts, func(h string) bool { return h == "oauth2.googleapis.com" }) // renews logins
		var out []proto.Credential
		for _, h := range hosts {
			out = append(out, bearer(h, a.Token))
		}
		// What version 1.6.3 writes (codeassistclient.StoredToken).
		out[0].Files = []proto.PlaceholderFile{file(".gemini/antigravity-cli/antigravity-oauth-token", false, map[string]any{
			"token":       map[string]any{"access_token": Placeholder, "token_type": "Bearer", "refresh_token": Placeholder, "expiry": far},
			"auth_method": "consumer",
		})}
		return out
	}},
	{"claude", func(a Account) []proto.Credential {
		c := bearer("api.anthropic.com", a.Token)
		c.Env = map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": Placeholder}
		return []proto.Credential{c}
	}},
	{"codex", func(a Account) []proto.Credential {
		c := bearer("chatgpt.com", a.Token)
		token := unsignedJWT(a)
		c.Files = []proto.PlaceholderFile{file(".codex/auth.json", false, map[string]any{
			"auth_mode": "chatgpt", "OPENAI_API_KEY": nil,
			"tokens":       map[string]any{"id_token": token, "access_token": token, "refresh_token": Placeholder, "account_id": a.AccountID},
			"last_refresh": far,
		})}
		return []proto.Credential{c, {Domain: c.Domain, Header: "ChatGPT-Account-ID", Value: a.AccountID, Allow: true, Shown: true}}
	}},
	{"copilot", func(a Account) []proto.Credential {
		c := bearer("api.githubcopilot.com", a.Token)
		c.Files = []proto.PlaceholderFile{file(".local/share/opencode/auth.json", true, map[string]any{
			"github-copilot": map[string]any{"type": "oauth", "refresh": Placeholder, "access": Placeholder, "expires": 0},
		})}
		return []proto.Credential{c}
	}},
	{"opencode-go", func(a Account) []proto.Credential {
		c := bearer("opencode.ai", a.Token)
		c.OnlySent, c.Env = true, map[string]string{"OPENCODE_API_KEY": Placeholder}
		return []proto.Credential{c, {Domain: c.Domain, Header: "X-Api-Key", Value: a.Token, OnlySent: true, Allow: true}}
	}},
}

func bearer(host, token string) proto.Credential {
	return proto.Credential{Domain: host, Header: "Authorization", Value: "Bearer " + token, Allow: true}
}

func file(path string, merge bool, v any) proto.PlaceholderFile {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // of what is written above
	}
	return proto.PlaceholderFile{Path: path, Data: string(b), Merge: merge}
}

// unsignedJWT is a token that opens nothing, with what codex reads in its own.
func unsignedJWT(a Account) string {
	part := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	auth := map[string]any{"chatgpt_account_id": a.AccountID}
	if a.Plan != "" {
		auth["chatgpt_plan_type"] = a.Plan
	}
	claims := map[string]any{"exp": far.Unix(), "https://api.openai.com/auth": auth}
	if a.Email != "" {
		claims["email"] = a.Email
	}
	return part(map[string]string{"alg": "none", "typ": "JWT"}) + "." + part(claims) + "." + base64.RawURLEncoding.EncodeToString([]byte(Placeholder))
}

// AccountAgents are the agents that can have accounts.
func AccountAgents() []string {
	out := make([]string, len(accountAgents))
	for i, a := range accountAgents {
		out[i] = a.name
	}
	return out
}

// AllAgents are those that agent_auth can name, with a login or an account.
func AllAgents() []string {
	l := append(Names(), AccountAgents()...)
	slices.Sort(l)
	return slices.Compact(l)
}

// CheckAuth refuses what can't be an agent_auth: each entry is an agent, or
// agent=name for one of its accounts, and an agent is there once.
func CheckAuth(entries []string) error {
	var seen []string
	for _, e := range entries {
		agent, name, named := strings.Cut(e, "=")
		switch {
		case !slices.Contains(AllAgents(), agent):
			return fmt.Errorf("unknown agent %q (there are: %s)", agent, strings.Join(AllAgents(), ", "))
		case named && name == "":
			return fmt.Errorf("%q names no account", e)
		case slices.Contains(seen, agent):
			return fmt.Errorf("agent %q is there twice", agent)
		}
		seen = append(seen, agent)
	}
	return nil
}

// Check returns an error that says what is wrong with a for agent, without the
// token.
func (a Account) Check(agent string) error {
	switch {
	case !slices.Contains(AccountAgents(), agent):
		return fmt.Errorf("unknown agent %q; accounts can be for %s", agent, strings.Join(AccountAgents(), ", "))
	case a.Token == "" || strings.ContainsFunc(a.Token, func(r rune) bool { return r <= ' ' || r > '~' }):
		return fmt.Errorf("token must be one line of ASCII, without spaces")
	case a.Token == Placeholder:
		return fmt.Errorf("token is the placeholder that sandboxes get")
	case agent == "claude" && strings.HasPrefix(a.Token, "sk-ant-api"):
		return fmt.Errorf("token is an API key, not a setup token: store it as a secret with the provider anthropic")
	case agent == "codex" && a.AccountID == "":
		return fmt.Errorf("codex needs account_id")
	}
	for name, v := range map[string]string{"account_id": a.AccountID, "email": a.Email, "plan": a.Plan} {
		if len(v) > 254 || strings.ContainsFunc(v, func(r rune) bool { return r < ' ' || r == 0x7f }) || name == "account_id" && strings.ContainsFunc(v, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return fmt.Errorf("%s must be one short line of text", name)
		}
	}
	return nil
}

// Credentials are where the token of a goes, with the placeholders for the
// sandbox. The agent is one that Check knows.
func (a Account) Credentials(agent string) []proto.Credential {
	i := slices.IndexFunc(accountAgents, func(x accountAgent) bool { return x.name == agent })
	return accountAgents[i].creds(a)
}

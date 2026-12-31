package authbundle

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const realToken = "the-real-token-of-the-vendor"

func TestAccountCredentials(t *testing.T) {
	want := map[string]struct {
		hosts, headers string
		env, path      string
	}{
		"agy":         {"www.googleapis.com daily-cloudcode-pa.googleapis.com", "Authorization Authorization", "", ".gemini/antigravity-cli/antigravity-oauth-token"},
		"claude":      {"api.anthropic.com", "Authorization", "CLAUDE_CODE_OAUTH_TOKEN", ""},
		"codex":       {"chatgpt.com chatgpt.com", "Authorization ChatGPT-Account-ID", "", ".codex/auth.json"},
		"copilot":     {"api.githubcopilot.com", "Authorization", "", ".local/share/opencode/auth.json"},
		"opencode-go": {"opencode.ai opencode.ai", "Authorization X-Api-Key", "OPENCODE_API_KEY", ""},
	}
	for _, agent := range AccountAgents() {
		a := Account{Token: realToken, AccountID: "acc-1", Email: "a@example.com", Plan: "plus"}
		if err := a.Check(agent); err != nil {
			t.Errorf("%s: %v", agent, err)
		}
		w := want[agent]
		var hosts, headers []string
		var env map[string]string
		var files []proto.PlaceholderFile
		for _, c := range a.Credentials(agent) {
			hosts, headers = append(hosts, c.Domain), append(headers, c.Header)
			if !c.Allow || c.AllowHTTP {
				t.Errorf("%s: %+v", agent, c)
			}
			if c.Env != nil {
				env = c.Env
			}
			files = append(files, c.Files...)
			if c.Shown != (c.Value == a.AccountID) {
				t.Errorf("%s: %s is shown: %t", agent, c.Header, c.Shown)
			}
			if c.Header == "Authorization" && c.Value != "Bearer "+realToken {
				t.Errorf("%s sends %q", agent, c.Value)
			}
		}
		if strings.Join(hosts, " ") != w.hosts || strings.Join(headers, " ") != w.headers {
			t.Errorf("%s: %q in %q", agent, headers, hosts)
		}
		if w.env != "" && env[w.env] != Placeholder || w.path != "" && (len(files) != 1 || files[0].Path != w.path || !json.Valid([]byte(files[0].Data))) {
			t.Errorf("%s: the sandbox gets %v and %v", agent, env, files)
		}
		b, _ := json.Marshal([]any{env, files})
		if strings.Contains(string(b), realToken) || len(env)+len(files) != 1 {
			t.Errorf("%s: the sandbox gets %s", agent, b)
		}
	}
}

// What codex reads in its file: it is logged in, with the plan and the account,
// and nothing is near its end.
func TestCodexFile(t *testing.T) {
	c := Account{Token: realToken, AccountID: "acc-1", Email: "a@example.com", Plan: "pro"}.Credentials("codex")
	var f struct {
		AuthMode string `json:"auth_mode"`
		Tokens   struct {
			ID      string `json:"id_token"`
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
			Account string `json:"account_id"`
		}
		LastRefresh time.Time `json:"last_refresh"`
	}
	if err := json.Unmarshal([]byte(c[0].Files[0].Data), &f); err != nil {
		t.Fatal(err)
	}
	if f.AuthMode != "chatgpt" || f.Tokens.Refresh == "" || f.Tokens.Account != "acc-1" || time.Until(f.LastRefresh) < 10*365*24*time.Hour {
		t.Errorf("%+v", f)
	}
	for _, token := range []string{f.Tokens.ID, f.Tokens.Access} {
		parts := strings.Split(token, ".")
		if len(parts) != 3 || parts[2] == "" {
			t.Fatalf("%q is no JWT", token)
		}
		b, err := base64.RawURLEncoding.DecodeString(parts[1])
		var claims struct {
			Exp   int64
			Email string
			Auth  struct {
				Plan    string `json:"chatgpt_plan_type"`
				Account string `json:"chatgpt_account_id"`
			} `json:"https://api.openai.com/auth"`
		}
		if err != nil || json.Unmarshal(b, &claims) != nil || claims.Email != "a@example.com" || claims.Auth.Plan != "pro" || claims.Auth.Account != "acc-1" ||
			time.Until(time.Unix(claims.Exp, 0)) < 10*365*24*time.Hour {
			t.Errorf("claims %s", b)
		}
	}
}

func TestAccountCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		agent string
		a     Account
		want  string
	}{
		"unknown agent":  {"nope", Account{Token: "t-1"}, "unknown agent"},
		"no token":       {"claude", Account{}, "one line"},
		"two lines":      {"claude", Account{Token: "SECR\nET"}, "one line"},
		"an API key":     {"claude", Account{Token: "sk-ant-api03-SECRET"}, "API key"},
		"placeholder":    {"claude", Account{Token: Placeholder}, "placeholder"},
		"no account":     {"codex", Account{Token: "SECRET"}, "account_id"},
		"header in it":   {"codex", Account{Token: "SECRET", AccountID: "a\r\nX: y"}, "account_id"},
		"email, 2 lines": {"claude", Account{Token: "SECRET", Email: "a\nb"}, "email"},
	} {
		if err := tc.a.Check(tc.agent); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "SECR") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

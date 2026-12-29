package gateway

// SecretProviders is where the keys of known APIs go and what their clients
// read them from. It is read when a secret is stored: what is stored doesn't change
// when a later version changes this.
var SecretProviders = map[string]SecretConfig{
	"anthropic": {
		Bindings: []Binding{{Domain: "api.anthropic.com", Header: "x-api-key", Format: FormatRaw}},
		Env:      []string{"ANTHROPIC_API_KEY"},
	},
	"openai": {
		Bindings: []Binding{{Domain: "api.openai.com", Header: "Authorization", Format: FormatBearer}},
		Env:      []string{"OPENAI_API_KEY", "CODEX_API_KEY"}, // codex exec reads only the second
	},
	"gemini": {
		Bindings: []Binding{{Domain: "generativelanguage.googleapis.com", Header: "x-goog-api-key", Format: FormatRaw}},
		Env:      []string{"GEMINI_API_KEY"},
	},
	"openrouter": {
		Bindings: []Binding{{Domain: "openrouter.ai", Header: "Authorization", Format: FormatBearer}},
		Env:      []string{"OPENROUTER_API_KEY"},
	},
	"github": {
		Bindings: []Binding{
			{Domain: "api.github.com", Header: "Authorization", Format: FormatBearer},
			{Domain: "github.com", Header: "Authorization", Format: FormatBasic + ":x-access-token"}, // git over https
		},
		Env: []string{"GITHUB_TOKEN", "GH_TOKEN"},
	},
	// The token of a Claude subscription, from claude setup-token.
	"claude": {
		Bindings:    []Binding{{Domain: "api.anthropic.com", Header: "Authorization", Format: FormatBearer}},
		Env:         []string{"CLAUDE_CODE_OAUTH_TOKEN"},
		Placeholder: "sk-ant-oat01-" + DefaultPlaceholder,
	},
}

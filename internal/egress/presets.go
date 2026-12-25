package egress

import (
	"maps"
	"slices"
)

// presets are named allowlists. They are expanded when a policy is written:
// what is stored is the list, so a later version of a preset changes nothing
// that exists.
var presets = map[string][]string{
	// Only the API of each: a coding agent works without the other hosts it
	// calls, such as telemetry.
	"anthropic":  {"api.anthropic.com"},
	"gemini":     {"generativelanguage.googleapis.com"},
	"openai":     {"api.openai.com"},
	"openrouter": {"openrouter.ai"},
	// What the official clients talk to when they are logged in with a
	// subscription (sp agent login): the API and where its session is renewed.
	"agy-sub":    {"oauth2.googleapis.com", "www.googleapis.com", "daily-cloudcode-pa.googleapis.com"},
	"claude-sub": {"api.anthropic.com", "claude.ai", "platform.claude.com", "console.anthropic.com"},
	"codex-sub":  {"chatgpt.com", "auth.openai.com", "api.openai.com"},
	"copilot-sub": {
		"github.com",
		"api.github.com",
		"api.githubcopilot.com",
		"api.individual.githubcopilot.com",
		"copilot-proxy.githubusercontent.com",
	},
	"coding": {
		"registry.npmjs.org",
		"pypi.org",
		"files.pythonhosted.org",
		"github.com",
		"api.github.com",
		"codeload.github.com",
	},
}

// "coding-agent" is what `sp code` gives a sandbox: Claude Code and Codex logged
// in with a subscription, the hosts of "coding", and where GitHub keeps the files
// of releases, from which T3 Code takes the server it runs in the sandbox.
func init() {
	var all []string
	for _, name := range []string{"coding", "claude-sub", "codex-sub"} {
		all = append(all, presets[name]...)
	}
	presets["coding-agent"] = append(all, "release-assets.githubusercontent.com")
}

// Preset returns the domains of a named allowlist.
func Preset(name string) ([]string, bool) {
	d, ok := presets[name]
	return slices.Clone(d), ok
}

// PresetNames lists the presets there are.
func PresetNames() []string { return slices.Sorted(maps.Keys(presets)) }

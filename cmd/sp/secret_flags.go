package main

import (
	"errors"
	"flag"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/gateway"
)

// secretProviders is where the keys of known APIs go and what their clients
// read them from. Only sp secret set uses it: what is stored doesn't change
// when a later version changes this.
var secretProviders = map[string]gateway.SecretConfig{
	"anthropic": {
		Bindings: []gateway.Binding{{Domain: "api.anthropic.com", Header: "x-api-key", Format: gateway.FormatRaw}},
		Env:      []string{"ANTHROPIC_API_KEY"},
	},
	"openai": {
		Bindings: []gateway.Binding{{Domain: "api.openai.com", Header: "Authorization", Format: gateway.FormatBearer}},
		Env:      []string{"OPENAI_API_KEY", "CODEX_API_KEY"}, // codex exec reads only the second
	},
	"gemini": {
		Bindings: []gateway.Binding{{Domain: "generativelanguage.googleapis.com", Header: "x-goog-api-key", Format: gateway.FormatRaw}},
		Env:      []string{"GEMINI_API_KEY"},
	},
	"openrouter": {
		Bindings: []gateway.Binding{{Domain: "openrouter.ai", Header: "Authorization", Format: gateway.FormatBearer}},
		Env:      []string{"OPENROUTER_API_KEY"},
	},
	"github": {
		Bindings: []gateway.Binding{
			{Domain: "api.github.com", Header: "Authorization", Format: gateway.FormatBearer},
			{Domain: "github.com", Header: "Authorization", Format: gateway.FormatBasic + ":x-access-token"}, // git over https
		},
		Env: []string{"GITHUB_TOKEN", "GH_TOKEN"},
	},
}

func secretProviderNames() string {
	return strings.Join(slices.Sorted(maps.Keys(secretProviders)), ", ")
}

// secretFlags are the flags of sp secret set that say where a secret goes and
// what a sandbox has in its place.
type secretFlags struct {
	provider, domain, header, placeholder string
	bind, env                             cliKVFlag
}

func (f *secretFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.provider, "provider", "", "a known API, with its host, header and variables: "+secretProviderNames())
	fs.Var(&f.bind, "bind", `a place it is sent to, as HOST=HEADER[:FORMAT], repeatable; the format is raw (default), bearer, basic for a "user:password" value, or basic:USER for a password`)
	fs.StringVar(&f.domain, "domain", "", `with --header, the same as one --bind: "api.example.com", or "*.example.com" with everything under it`)
	fs.StringVar(&f.header, "header", "", `the header it is sent in, e.g. "Authorization"`)
	fs.Var(&f.env, "env", `variables that programs look for it in, comma-separated, repeatable ("" = none)`)
	fs.StringVar(&f.placeholder, "placeholder", "", "what those variables hold in its place, for programs that check how a key looks (default "+gateway.DefaultPlaceholder+")")
}

// config is what the flags say, over what the secret had: nil for a new one.
func (f *secretFlags) config(old *gateway.SecretConfig) (gateway.SecretConfig, error) {
	var c gateway.SecretConfig
	single := f.domain != "" || f.header != ""
	switch {
	case f.provider != "":
		if f.bind != nil || single {
			return c, errors.New("--provider says where the secret goes: use it without --bind, --domain and --header")
		}
		p, ok := secretProviders[f.provider]
		if !ok {
			return c, fmt.Errorf("--provider: there is no provider %q (want %s); for another API use --bind", f.provider, secretProviderNames())
		}
		c = p
	case f.bind != nil && single:
		return c, errors.New("use either --bind or --domain and --header")
	case old != nil:
		c = *old
	}
	if f.bind != nil {
		c.Bindings = nil
		for _, s := range f.bind {
			domain, rest, ok := strings.Cut(s, "=")
			header, format, hasFormat := strings.Cut(rest, ":")
			if !ok || domain == "" || header == "" || hasFormat && format == "" {
				return c, fmt.Errorf("--bind %q: want HOST=HEADER or HOST=HEADER:FORMAT", s)
			}
			c.Bindings = append(c.Bindings, gateway.Binding{Domain: domain, Header: header, Format: format})
		}
	}
	if single {
		b := gateway.Binding{}
		if len(c.Bindings) == 1 {
			b = c.Bindings[0]
		} else if len(c.Bindings) > 1 && (f.domain == "" || f.header == "") {
			return c, errors.New("the secret goes to several places: say all of them with --bind")
		}
		if f.domain != "" {
			b.Domain = f.domain
		}
		if f.header != "" {
			b.Header = f.header
		}
		c.Bindings = []gateway.Binding{b}
	}
	if len(c.Bindings) == 0 || c.Bindings[0].Domain == "" || c.Bindings[0].Header == "" {
		return c, errors.New("a new secret needs --provider, --bind, or --domain and --header")
	}
	if f.env != nil {
		c.Env = nil
		for _, name := range strings.Split(strings.Join(f.env, ","), ",") {
			if name = strings.TrimSpace(name); name != "" {
				c.Env = append(c.Env, name)
			}
		}
		if len(c.Env) == 0 {
			c.Placeholder = ""
		}
	}
	if f.placeholder != "" {
		c.Placeholder = f.placeholder
	}
	return c, nil
}

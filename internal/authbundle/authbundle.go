// Package authbundle knows where the coding agents keep the session of a
// subscription login, and what of it travels between a sandbox and the
// gateway. It never looks inside a session.
package authbundle

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// MaxFile bounds one file of a session.
const MaxFile = 64 << 10

// SetupTokenFile holds what `claude setup-token` printed: the guest gives it
// to the commands as CLAUDE_CODE_OAUTH_TOKEN.
const SetupTokenFile = ".safepit-setup-token"

// Agent is a coding agent whose subscription login a sandbox can have.
type Agent struct {
	Name   string
	Preset string // the egress it needs
	// Dir is where it keeps its session, relative to HOME. The guest puts it
	// in memory: the agents replace the file by a rename, which would turn a
	// link to the file alone into a file on the disk.
	Dir string
	// Keep are the directories under Dir that stay on the disk.
	Keep []string
	// Files are the only ones that leave or enter a sandbox, relative to Dir.
	Files []string
	// FileLinks: only Files go to memory, the rest of Dir stays as it is. For
	// an agent that writes its session in place.
	FileLinks bool
	// Exclusive: the vendor ends a session used in two places at once.
	Exclusive bool
}

var agents = []Agent{
	{
		Name: "agy", Preset: "agy-sub",
		Dir:   ".gemini/antigravity-cli",
		Files: []string{"antigravity-oauth-token"},
	},
	{
		Name: "claude", Preset: "claude-sub",
		Dir: ".claude",
		Keep: []string{"agents", "commands", "debug", "file-history", "plugins", "projects",
			"shell-snapshots", "skills", "todos"},
		Files: []string{".credentials.json", SetupTokenFile},
	},
	{
		Name: "codex", Preset: "codex-sub",
		Dir:       ".codex",
		Keep:      []string{"log", "sessions"},
		Files:     []string{"auth.json"},
		Exclusive: true,
	},
	{
		Name: "opencode", Preset: "copilot-sub",
		Dir:       ".local/share/opencode",
		Files:     []string{"auth.json"},
		FileLinks: true,
	},
}

// Get returns the agent called name.
func Get(name string) (Agent, bool) {
	i := slices.IndexFunc(agents, func(a Agent) bool { return a.Name == name })
	if i < 0 {
		return Agent{}, false
	}
	return agents[i], true
}

// Names lists the agents.
func Names() []string {
	out := make([]string, len(agents))
	for i, a := range agents {
		out[i] = a.Name
	}
	return out
}

// CheckNames refuses unknown and repeated agents.
func CheckNames(names []string) error {
	for i, n := range names {
		if _, ok := Get(n); !ok {
			return fmt.Errorf("unknown agent %q (there are: %s)", n, strings.Join(Names(), ", "))
		}
		if slices.Contains(names[:i], n) {
			return fmt.Errorf("agent %q is there twice", n)
		}
	}
	return nil
}

// Check refuses a bundle that is not what its agent keeps. The errors never
// have anything of the content.
func Check(b proto.AuthBundle) error {
	a, ok := Get(b.Agent)
	if !ok {
		return fmt.Errorf("unknown agent %q", b.Agent)
	}
	for name, f := range b.Files {
		if !slices.Contains(a.Files, name) {
			return fmt.Errorf("%q is not a session file of %s", name, a.Name)
		}
		if err := CheckFile(name, f.Data); err != nil {
			return err
		}
	}
	return nil
}

// CheckFile refuses a file that is empty, too big, or cut in the middle of a
// write.
func CheckFile(name string, data []byte) error {
	switch {
	case len(data) == 0:
		return fmt.Errorf("%s is empty", name)
	case len(data) > MaxFile:
		return fmt.Errorf("%s is over %d bytes", name, MaxFile)
	case strings.HasSuffix(name, ".json") && !json.Valid(data):
		return fmt.Errorf("%s is not valid JSON", name)
	}
	return nil
}

// ModTime is when the session last changed.
func ModTime(b proto.AuthBundle) time.Time {
	var t time.Time
	for _, f := range b.Files {
		if f.ModTime.After(t) {
			t = f.ModTime
		}
	}
	return t
}

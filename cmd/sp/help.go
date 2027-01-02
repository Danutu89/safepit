package main

import (
	"fmt"
	"io"
	"strings"
)

// helpLine is a command as `sp help` shows it. The first word of use is its
// name in the switch of main.
type helpLine struct{ use, about string }

func (l helpLine) name() string {
	name, _, _ := strings.Cut(l.use, " ")
	name, _, _ = strings.Cut(name, "|")
	return name
}

type helpGroup struct {
	title string
	lines []helpLine
}

// helpGroups are the commands by what they are for, the everyday ones first.
var helpGroups = []helpGroup{
	{"Every day", []helpLine{
		{"create [flags]", "create a sandbox (prints its id)"},
		{"exec [flags] <id> <cmd...>", "run a command in a sandbox (-it: in a terminal)"},
		{"cp [-r] <src> <dst>", "copy files to or from a sandbox (<id>:/path)"},
		{"ls [--meta K=V] [-q]", "list your sandboxes"},
		{"status <id>", "show one sandbox: state, size, expiry and what runs"},
		{"rm <id>...", "destroy sandboxes"},
	}},
	{"Servers and long commands", []helpLine{
		{"preview <id> <port>", "print the URL of a server in a sandbox"},
		{"logs [-f] <id> [job]", "print what a job wrote (the same as sp jobs logs)"},
		{"jobs ls|logs|wait|kill <id>", "follow and end what sp exec --background started"},
		{"history <id> [--json]", "list what ran in a sandbox through exec"},
		{"output <id> [exec-id]", "show what a command of the history printed"},
	}},
	{"Work in a sandbox yourself", []helpLine{
		{"code [flags]", "create a sandbox for Claude Code, Codex and editors over SSH"},
		{"shell [flags] <id>", "open a shell in a sandbox"},
		{"desktop [flags] <id>", "start the desktop of a sandbox and print its link (--stream: one to share)"},
		{"desktop screenshot <id>", "take a picture of the desktop of a sandbox"},
		{"ssh-config [--install]", "make <id>.safepit an SSH host (ssh, VS Code, Cursor, Zed)"},
		{"tunnel [flags] <id> <port>", "connect stdin/stdout to a port of a sandbox (an ssh ProxyCommand)"},
	}},
	{"Change or keep a sandbox", []helpLine{
		{"firewall get|set <id>", "show or change what a sandbox may reach"},
		{"access ls|approve|deny", "decide, as the human, what agents asked to reach"},
		{"set [flags] <id>", "change its name or when it is deleted"},
		{"resize [flags] <id>", "change its CPUs, memory or disk, keeping its files"},
		{"pause <id>", "stop a sandbox until you resume it"},
		{"resume <id>", "let a paused sandbox go on"},
		{"fork [--count N] <id>", "copy a sandbox, with its memory, one or more times"},
		{"snapshot save|ls|rm|files", "keep a sandbox under a name, to start others from"},
		{"snapshot import <image>", "make a snapshot out of a Docker image"},
		{"restore <id> --snapshot N", "put a snapshot in the place of what a sandbox has"},
		{"rebuild [flags] <id>", "give it the current image of its template, keeping its files"},
	}},
	{"Your server and your agents", []helpLine{
		{"whoami", "show the server, your API key's name and what it may do"},
		{"templates", "list what a sandbox can start from"},
		{"connect <user@server>", "link this computer to your server: key and SSH, once"},
		{"login [--url URL]", "save and check an API key"},
		{"mcp install <agent>", "give claude, codex, cursor, vscode, opencode or gemini the MCP server of Safepit"},
		{"mcp check <agent>", "start that agent with a prompt that tries the MCP server"},
		{"skills install [-y]", "teach the coding agents on this computer to use sp"},
		{"agent login|ls|logout", "log in to coding agents with a subscription"},
		{"webhook create|ls|...", "be told over HTTPS what happens to your sandboxes"},
		{"upgrade [--check] [version]", "replace this sp with the latest release or the given one"},
		{"version", "print the version of this sp"},
	}},
	{"On the server itself", []helpLine{
		{"server [flags]", "run gateway + node (or one role with --role)"},
		{"server upgrade [vX.Y.Z]", "upgrade this server while its sandboxes run (--check, --to-previous)"},
		{"server status [--all]", "what serves here and what older processes still have open, or every gateway and node"},
		{"join <gateway-url>", "add this machine as a node (join token in SAFEPIT_JOIN_TOKEN)"},
		{"doctor [flags]", "check this host for a production runtime"},
		{"template pull <name>", "install another template, like docker, without Docker"},
		{"key create|ls|set|revoke", "manage API keys and their limits in the local store"},
		{"secret set|ls|rm", "manage the secrets that sandboxes use without seeing them"},
		{"migrate [--check]", "bring the database up to date before a new version starts"},
		{"token create|ls|revoke", "manage join tokens in the local store"},
		{"node ls|rotate|revoke", "manage node tokens in the local store"},
		{"node cordon|uncordon <id>", "stop giving a node new sandboxes, or start again"},
		{"node label <id> NAME=VALUE", "say whose machine a node is, where, of which kind, and in which pool"},
		{"node drain <id>", "move everything off a node, for a reboot of its host"},
		{"node move <sandbox>", "move a sandbox to another node"},
		{"node sleep-all <id>", "put all sandboxes of a node to sleep, before its machine reboots"},
		{"node lost <id>", "give up a node that is gone: others wake what slept on it"},
		{"node check", "the entry test of this machine: a node that needs it is closed until it passes"},
		{"admin create|ls|rotate|revoke", "manage the tokens of the admin API"},
		{"owner ls|set|suspend|resume", "limits, default template and suspension of an owner"},
		{"node stop-sandboxes", "stop the VMs a stopped node left running"},
		{"snapshots prune-images", "remove unused template images from an S3 snapshot store"},
		{"snapshots prune-templates", "remove unused template snapshots from an S3 snapshot store"},
		{"run [flags] -- <cmd...>", "run a command in a throwaway local sandbox, without isolation"},
	}},
}

func helpCommands() (all []helpLine) {
	for _, g := range helpGroups {
		all = append(all, g.lines...)
	}
	return all
}

func commandNames() (names []string) {
	for _, c := range helpCommands() {
		names = append(names, c.name())
	}
	return names
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "Safepit - sandboxes for AI agents")
	for _, g := range helpGroups {
		fmt.Fprintf(w, "\n%s:\n", g.title)
		for _, l := range g.lines {
			fmt.Fprintf(w, "  sp %-28s %s\n", l.use, l.about)
		}
	}
	fmt.Fprint(w, `
For example:
  id=$(sp create --template coding-agent --timeout 2h)
  sp exec "$id" ls -la
  sp rm "$id"

sp help <command> lists its flags.
`)
}

// helpArgs turns `sp help <command>...` into `sp <command>... -h`.
func helpArgs(args []string) []string {
	if len(args) > 2 && args[1] == "help" && !isHelp(args[2]) {
		return append(append([]string{args[0]}, args[2:]...), "-h")
	}
	return args
}

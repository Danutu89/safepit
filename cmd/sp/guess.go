package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

// What sp says to a command or a flag that it doesn't have: the one that was
// probably meant, in a line or two. Agents guess, and read all that is printed.

// commandGuesses are the names that other tools have for the commands of sp.
var commandGuesses = map[string]string{
	"delete": "rm", "del": "rm", "remove": "rm", "destroy": "rm", "kill": "rm", "stop": "rm", "terminate": "rm",
	"list": "ls", "ps": "ls", "sandboxes": "ls",
	"execute": "exec", "cmd": "exec", "command": "exec",
	"start": "create", "new": "create", "up": "create", "launch": "create", "spawn": "create", "sandbox": "create",
	"ssh": "shell", "sh": "shell", "bash": "shell", "attach": "shell", "enter": "shell", "terminal": "shell", "console": "shell",
	"copy": "cp", "upload": "cp", "download": "cp", "push": "cp", "pull": "cp", "scp": "cp",
	"info": "status", "inspect": "status", "show": "status", "get": "status", "describe": "status",
	"url": "preview", "expose": "preview", "port": "preview", "open": "preview",
	"me": "whoami", "auth": "whoami", "limits": "whoami",
	"image": "templates", "images": "templates",
	"network": "firewall", "egress": "firewall", "allow": "firewall",
	"clone": "fork", "skill": "skills",
}

// commandNotes are for guesses that may have meant something else.
var commandNotes = map[string]string{
	"stop": ` ("sp pause" keeps it for later)`,
	"kill": ` (for a job in it: "sp jobs kill")`,
	"ssh":  ` (for an editor: "sp ssh-config")`,
}

// unknownCommand is the message for a command that sp doesn't have.
func unknownCommand(name string) string {
	msg := fmt.Sprintf("sp: unknown command %q", sanitizeCell(name))
	guess := commandGuesses[strings.ToLower(name)]
	if guess == "" {
		guess = closest(name, commandNames())
	}
	if guess != "" {
		about := ""
		for _, c := range helpCommands() {
			if c.name() == guess {
				about = " - " + c.about
				break
			}
		}
		msg += fmt.Sprintf(": did you mean \"sp %s\"%s%s?", guess, about, commandNotes[strings.ToLower(name)])
	}
	return msg + "\nsp: run sp help for all the commands, sp help <command> for one\n"
}

// flagGuesses are the names that other tools have for flags, each with those of
// sp in the order to try them.
var flagGuesses = map[string][]string{
	"workdir": {"cwd"}, "dir": {"cwd"}, "cd": {"cwd"}, "directory": {"cwd"}, "w": {"cwd"},
	"env": {"e"}, "u": {"user"}, "image": {"template", "snapshot"}, "t": {"template"}, "from": {"snapshot"},
	"ttl": {"timeout"}, "expires": {"timeout"}, "lifetime": {"timeout"},
	"d": {"background"}, "detach": {"background"}, "bg": {"background"}, "stdin": {"i"}, "interactive": {"it", "i"}, "tty": {"t"},
	"c": {"shell"}, "command": {"shell"}, "script": {"setup-file"},
	"cpu": {"vcpus"}, "cpus": {"vcpus"}, "mem": {"memory"}, "ram": {"memory"}, "storage": {"disk"},
	"follow": {"f"}, "recursive": {"r"}, "quiet": {"q"}, "yes": {"y", "yes"}, "force": {"y"},
	"output": {"o", "json"}, "format": {"json"}, "filter": {"meta"}, "label": {"metadata", "meta"},
	"hosts": {"allow"}, "domains": {"allow"}, "network": {"allow"}, "server": {"url"}, "host": {"url"}, "number": {"count"}, "n": {"count"},
}

// parseFlags is fs.Parse whose errors are short: they name the flag that was
// probably meant instead of printing all of them. A flag set made with
// ExitOnError still exits.
func parseFlags(fs *flag.FlagSet, args []string) error {
	usage, out, handling := fs.Usage, fs.Output(), fs.ErrorHandling()
	fs.Init(fs.Name(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	err := fs.Parse(args)
	fs.Init(fs.Name(), handling)
	fs.SetOutput(out)
	fs.Usage = usage
	if err == nil {
		return nil
	}
	if errors.Is(err, flag.ErrHelp) {
		if usage == nil {
			fmt.Fprintf(out, "Usage of sp %s:\n", fs.Name())
			fs.PrintDefaults()
		} else {
			usage()
		}
	} else {
		err = flagError(fs, err)
	}
	if handling == flag.ExitOnError {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		printError(os.Stderr, err)
		os.Exit(2)
	}
	return err
}

// flagError says which flag was meant, or what a value looks like.
func flagError(fs *flag.FlagSet, err error) error {
	msg := err.Error()
	more := fmt.Sprintf(" (sp %s -h lists the flags)", fs.Name())
	if name, ok := strings.CutPrefix(msg, "flag provided but not defined: -"); ok {
		msg = fmt.Sprintf("%s: unknown flag %s", fs.Name(), dashed(name))
		if guess := guessFlag(fs, name); guess != "" {
			msg += ": did you mean " + dashed(guess) + "?"
		}
		return errors.New(msg + more)
	}
	if _, name, ok := strings.Cut(msg, " for flag -"); ok && strings.HasSuffix(msg, ": parse error") {
		name, _, _ = strings.Cut(name, ":")
		if f := fs.Lookup(name); f != nil {
			if g, ok := f.Value.(flag.Getter); ok {
				if _, ok := g.Get().(time.Duration); ok {
					return errors.New(strings.TrimSuffix(msg, "parse error") + "want a duration such as 30s, 5m or 2h")
				}
			}
		}
	}
	return fmt.Errorf("%s: %w%s", fs.Name(), err, more)
}

func guessFlag(fs *flag.FlagSet, name string) string {
	for _, g := range flagGuesses[name] {
		if fs.Lookup(g) != nil {
			return g
		}
	}
	var names []string
	fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
	return closest(name, names)
}

// dashed writes a flag as the docs of sp do.
func dashed(name string) string {
	if len(name) == 1 || name == "it" {
		return "-" + name
	}
	return "--" + name
}

// closest returns the one of names that s was probably meant to be, or "".
func closest(s string, names []string) string {
	s = strings.ToLower(s)
	best, at := "", 3 // more than two mistakes is another word
	for _, n := range names {
		d := editDistance(s, n)
		if len(s) > 2 && strings.HasPrefix(n, s) {
			d = min(d, 1)
		}
		// Of a short word, little is left after two mistakes.
		if d < at && d*2 < max(len(s), len(n)) && d < len(s) {
			best, at = n, d
		}
	}
	return best
}

// editDistance counts the letters to add, drop, change or swap with the next.
func editDistance(a, b string) int {
	if len(a) > 64 || len(b) > 64 {
		return 64
	}
	var before []int
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(a); i++ {
		next := make([]int, len(b)+1)
		next[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			next[j] = min(row[j]+1, next[j-1]+1, row[j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				next[j] = min(next[j], before[j-2]+1)
			}
		}
		before, row = row, next
	}
	return row[len(b)]
}

// isHelp reports whether arg asks what a group of commands has.
func isHelp(arg string) bool {
	return slices.Contains([]string{"help", "-h", "-help", "--help"}, arg)
}

package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/client"
)

const (
	mcpInstallUsage = "usage: sp mcp install <claude|codex|cursor|vscode|opencode|gemini> [--sandbox ID] [--dir PATH] [--save-key] [--no-skills] [--print] [--url URL]"
	mcpCheckUsage   = "usage: sp mcp check <claude|codex|cursor|vscode|opencode|gemini> [--sandbox ID] [--print]"
	mcpUsage        = mcpInstallUsage + "\n" + "       sp mcp check <agent> [--sandbox ID] [--print]"
)

// mcpKeyVar is the variable the configuration of an agent names for the API key.
const mcpKeyVar = "SAFEPIT_API_KEY"

var sandboxID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func cmdMCP(args []string) error {
	if len(args) == 0 {
		return errors.New(mcpUsage)
	}
	switch {
	case args[0] == "install":
		return mcpInstall(args[1:])
	case args[0] == "check":
		return mcpCheck(args[1:])
	case isHelp(args[0]):
		fmt.Fprintln(cliErr, mcpUsage)
		return nil
	}
	return fmt.Errorf("mcp: unknown command %q\n%s", args[0], mcpUsage)
}

func mcpInstall(args []string) error {
	fs, urlFlag := apiFlags("mcp install", mcpInstallUsage,
		"Adds the MCP server of Safepit to the configuration of a coding agent, and leaves all",
		"else in that file as it is. The key is not written there: the file names a variable.",
		"It also teaches the agent to use sp, as sp skills install does.")
	sandbox := fs.String("sandbox", "", "only this sandbox, with a token that opens nothing else (default: all that the API key may use)")
	dir := fs.String("dir", "", "write the configuration of the project in `PATH` (default: yours, for every project)")
	noSkills := fs.Bool("no-skills", false, "do not install the skill that teaches the agent to use sp")
	saveKey := fs.Bool("save-key", false, "also keep the key of $SAFEPIT_API_KEY in a file that only you can read, for when that is set for this command alone")
	show := fs.Bool("print", false, "print what would be added and change nothing")
	name, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if name == "" {
		return errors.New(mcpInstallUsage)
	}
	agent, ok := mcpAgents[name]
	if !ok {
		return fmt.Errorf("mcp install: unknown agent %q: want %s; for another one give it the URL of --print and a Bearer token", name, mcpAgentNames())
	}
	if *sandbox != "" && !sandboxID.MatchString(*sandbox) {
		return fmt.Errorf("mcp install: %q is not a sandbox id: see sp ls", *sandbox)
	}
	base, _, _, err := cliResolveURL(*urlFlag)
	if err != nil {
		return err
	}
	dest, err := cliResolveSSH(*urlFlag)
	if err != nil {
		return err
	}
	if dest != "" {
		return fmt.Errorf("this computer reaches the gateway only through SSH (%s), and %s opens MCP servers by their URL: %s would lead nowhere. "+
			"MCP needs a URL that answers from here: give the server one (https, or a tailnet) and run sp connect again, "+
			"or let the agent use sp itself, which works through SSH: sp skills install", dest, name, base)
	}
	path, err := agent.path(*dir)
	if err != nil {
		return err
	}
	srv := mcpServer{name: "safepit", url: base + "/mcp", keyVar: mcpKeyVar}
	if *sandbox != "" {
		srv.name += "-" + *sandbox
		srv.url += "/" + *sandbox
		srv.keyVar = mcpVarOf(*sandbox)
	}
	if srv.keyFile, err = mcpKeyFile(srv.keyVar); err != nil {
		return err
	}
	if *show {
		added, err := agent.edit(nil, srv)
		if err != nil {
			return err
		}
		if agent.readsFile {
			fmt.Fprintf(cliErr, "sp: goes in %s; the key must be in %s\n", sanitizeCell(path), sanitizeCell(srv.keyFile))
		} else {
			fmt.Fprintf(cliErr, "sp: goes in %s; %s must hold the key where %s starts\n", sanitizeCell(path), srv.keyVar, name)
		}
		_, err = cliOut.Write(added)
		return err
	}

	// Before the key or a token: a file that can't be changed needs neither.
	if _, err := editConfig(path, true, func(old []byte) ([]byte, error) { return agent.edit(old, srv) }); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	keyFile, err := mcpKey(ctx, *urlFlag, *sandbox, srv, *saveKey || agent.readsFile)
	if err != nil {
		return err
	}
	changed, err := editConfig(path, false, func(old []byte) ([]byte, error) { return agent.edit(old, srv) })
	if err != nil {
		return err
	}
	if changed {
		fmt.Fprintf(cliOut, "added the MCP server %s (%s) to %s\n", srv.name, srv.url, sanitizeCell(path))
	} else {
		fmt.Fprintf(cliOut, "up to date: the MCP server %s (%s) in %s\n", srv.name, srv.url, sanitizeCell(path))
	}
	switch {
	case agent.readsFile:
		fmt.Fprintf(cliOut, "the key is in %s, which only you can read; %s takes it from there\n", sanitizeCell(keyFile), name)
	case keyFile == "":
		fmt.Fprintf(cliOut, "%s reads the key from %s, which is set in this shell: set it wherever %s starts\n", name, srv.keyVar, name)
	default:
		fmt.Fprintf(cliOut, "the key is in %s, which only you can read. Start %s with it:\n  %s=\"$(cat %s)\" %s\n", sanitizeCell(keyFile), name, srv.keyVar, shellQuote(keyFile), cmp.Or(agent.program, name))
	}
	if agent.note != "" && *dir != "" {
		fmt.Fprintln(cliOut, agent.note)
	}
	// The skill is about all that the API key may use, so not for one sandbox.
	if !*noSkills && *sandbox == "" {
		file, err := agent.skillFile(*dir)
		if err == nil {
			err = putSkill([]string{file})
		}
		if err != nil { // the server is there all the same
			fmt.Fprintf(cliErr, "warning: the skill was not installed: %v\n", sanitizeError(err))
		}
	}
	return nil
}

// mcpVarOf is the variable with the token for one sandbox.
func mcpVarOf(sandbox string) string {
	return "SAFEPIT_MCP_TOKEN_" + strings.ToUpper(strings.ReplaceAll(sandbox, "-", "_"))
}

// mcpKeyFile is where sp keeps what goes into that variable, or into mcpKeyVar.
func mcpKeyFile(keyVar string) (string, error) {
	conf, err := cliConfigPath()
	return filepath.Join(filepath.Dir(conf), "mcp", keyVar), err
}

// mcpKey makes sure that there is a key for the agent, and returns the file it
// is in, or "" when it is in this shell's environment and not wanted in the file.
func mcpKey(ctx context.Context, urlFlag, sandbox string, srv mcpServer, inFile bool) (string, error) {
	base, key, err := cliResolveConn(urlFlag)
	if err != nil {
		return "", err
	}
	c, err := cliNewClient(base, key)
	if err != nil {
		return "", err
	}
	if sandbox == "" {
		if err := c.CheckMCP(ctx, ""); err != nil {
			return "", cliError(base, err)
		}
		if os.Getenv(mcpKeyVar) != "" && !inFile {
			return "", nil
		}
	}
	file := srv.keyFile
	if sandbox != "" {
		// The server shows a token once, but the one from before may still work.
		if old, err := os.ReadFile(file); err == nil {
			if tc, err := cliNewClient(base, strings.TrimSpace(string(old))); err == nil && tc.CheckMCP(ctx, sandbox) == nil {
				return file, os.Chmod(file, 0o600)
			}
		}
		if key, err = newMCPToken(ctx, base, c, sandbox); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return "", err
	}
	return file, writeAtomic(file, []byte(key+"\n"), 0o600)
}

func newMCPToken(ctx context.Context, base string, c *client.Client, sandbox string) (string, error) {
	t, err := c.CreateMCPToken(ctx, sandbox)
	if err != nil {
		return "", cliError(base, err)
	}
	return t.Token, nil
}

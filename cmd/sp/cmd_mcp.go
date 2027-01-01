package main

import (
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

const mcpUsage = "usage: sp mcp install <claude|codex|cursor> [--sandbox ID] [--dir PATH] [--no-skills] [--print] [--url URL]"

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
	case isHelp(args[0]):
		fmt.Fprintln(cliErr, mcpUsage)
		return nil
	}
	return fmt.Errorf("mcp: unknown command %q\n%s", args[0], mcpUsage)
}

func mcpInstall(args []string) error {
	fs, urlFlag := apiFlags("mcp install", mcpUsage,
		"Adds the MCP server of Safepit to the configuration of a coding agent, and leaves all",
		"else in that file as it is. The key is not written there: the file names a variable.",
		"It also teaches the agent to use sp, as sp skills install does.")
	sandbox := fs.String("sandbox", "", "only this sandbox, with a token that opens nothing else (default: all that the API key may use)")
	dir := fs.String("dir", "", "write the configuration of the project in `PATH` (default: yours, for every project)")
	noSkills := fs.Bool("no-skills", false, "do not install the skill that teaches the agent to use sp")
	show := fs.Bool("print", false, "print what would be added and change nothing")
	name, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if name == "" {
		return errors.New(mcpUsage)
	}
	agent, ok := mcpAgents[name]
	if !ok {
		return fmt.Errorf("mcp install: unknown agent %q: want claude, codex or cursor; for another one give it the URL of --print and a Bearer token", name)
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
		srv.keyVar = "SAFEPIT_MCP_TOKEN_" + strings.ToUpper(strings.ReplaceAll(*sandbox, "-", "_"))
	}
	if *show {
		added, err := agent.edit(nil, srv)
		if err != nil {
			return err
		}
		fmt.Fprintf(cliErr, "sp: goes in %s; %s must hold the key where %s starts\n", sanitizeCell(path), srv.keyVar, name)
		_, err = cliOut.Write(added)
		return err
	}

	// Before the key or a token: a file that can't be changed needs neither.
	if _, err := editConfig(path, true, func(old []byte) ([]byte, error) { return agent.edit(old, srv) }); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	keyFile, err := mcpKey(ctx, *urlFlag, *sandbox, srv.keyVar)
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
	if keyFile == "" {
		fmt.Fprintf(cliOut, "%s reads the key from %s, which is set in this shell: set it wherever %s starts\n", name, srv.keyVar, name)
	} else {
		fmt.Fprintf(cliOut, "the key is in %s, which only you can read. Start %s with it:\n  %s=\"$(cat %s)\" %s\n", sanitizeCell(keyFile), name, srv.keyVar, shellQuote(keyFile), name)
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

// mcpKey makes sure that there is a key for the agent, and returns the file it
// is in, or "" when it is in this shell's environment.
func mcpKey(ctx context.Context, urlFlag, sandbox, keyVar string) (string, error) {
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
		if os.Getenv(mcpKeyVar) != "" {
			return "", nil
		}
	}
	conf, err := cliConfigPath()
	if err != nil {
		return "", err
	}
	file := filepath.Join(filepath.Dir(conf), "mcp", keyVar)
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

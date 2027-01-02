package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
)

// The prompts of sp mcp check. The web app shows the same words.
const (
	mcpCheckPrompt = "Check that the Safepit MCP server works. Use only its tools: create_sandbox, then exec `echo safepit-ok` in it, " +
		"write_file /tmp/safepit-check.txt with the text ok and read_file it back, then stop_sandbox to delete it. " +
		"Say for each step whether it passed, and stop at the first one that fails."
	mcpCheckSandboxPrompt = "Check that the Safepit MCP server works in the sandbox %s. Use only its tools: exec `echo safepit-ok`, " +
		"write_file /tmp/safepit-check.txt with the text ok and read_file it back. " +
		"Say for each step whether it passed, and stop at the first one that fails."
)

func mcpCheck(args []string) error {
	fs := cliFlagSet("mcp check")
	sandbox := fs.String("sandbox", "", "the server of this sandbox, as added by sp mcp install --sandbox")
	show := fs.Bool("print", false, "only print the prompt")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, mcpCheckUsage)
		fmt.Fprintln(cliErr, "Starts a coding agent, with the key that sp mcp install saved, and asks it to try each")
		fmt.Fprintln(cliErr, "step with the MCP server of Safepit. For cursor and vscode it prints what to ask them.")
		cliPrintDefaults(fs)
	}
	name, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if name == "" {
		return errors.New(mcpCheckUsage)
	}
	agent, ok := mcpAgents[name]
	if !ok {
		return fmt.Errorf("mcp check: unknown agent %q: want %s", name, mcpAgentNames())
	}
	prompt, keyVar, again := mcpCheckPrompt, mcpKeyVar, "sp mcp check "+name
	install := "sp mcp install " + name
	if *sandbox != "" {
		if !sandboxID.MatchString(*sandbox) {
			return fmt.Errorf("mcp check: %q is not a sandbox id: see sp ls", *sandbox)
		}
		prompt, keyVar = fmt.Sprintf(mcpCheckSandboxPrompt, *sandbox), mcpVarOf(*sandbox)
		again += " --sandbox " + *sandbox
		install += " --sandbox " + *sandbox
	}
	if *show {
		fmt.Fprintln(cliOut, prompt)
		return nil
	}
	if agent.start == nil {
		fmt.Fprintf(cliErr, "sp can't ask %s by itself. Open it and paste this into its chat:\n\n", name)
		fmt.Fprintln(cliOut, prompt)
		return nil
	}
	program := cmp.Or(agent.program, name)
	path, err := exec.LookPath(program)
	if err != nil {
		fmt.Fprintf(cliErr, "%s is not installed here: there is no %s in PATH. Once it is, run %s, or paste this into it:\n\n", name, program, again)
		fmt.Fprintln(cliOut, prompt)
		return nil
	}
	env := os.Environ()
	if os.Getenv(keyVar) == "" {
		file, err := mcpKeyFile(keyVar)
		if err != nil {
			return err
		}
		key, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("there is no key for %s here yet (%w): run %s first", name, err, install)
		}
		env = slices.DeleteFunc(env, func(v string) bool { return strings.HasPrefix(v, keyVar+"=") })
		env = append(env, keyVar+"="+strings.TrimSpace(string(key)))
	}
	in, ok := cliIn.(*os.File)
	out, ok2 := cliOut.(*os.File)
	if !ok || !ok2 || !isTerminal(in.Fd()) || !isTerminal(out.Fd()) {
		return fmt.Errorf("%s needs a terminal. Run this in one: %s\nor ask it yourself:\n\n%s", name, again, prompt)
	}
	fmt.Fprintf(cliErr, "starting %s, which tries the MCP server of Safepit\n", name)
	// In the place of sp, so that the terminal and its signals are the agent's.
	if err := syscall.Exec(path, append([]string{program}, agent.start(prompt)...), env); err != nil {
		return fmt.Errorf("start %s: %w", path, err)
	}
	return nil
}

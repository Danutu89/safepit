package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/proto"
)

// agentTemplate has the coding agents.
const agentTemplate = "coding-agent"

const createUsage = "usage: sp create [--template NAME] [--timeout D] [-e K=V]... [--env-file PATH]... [--secret NAMES]... [--agent-auth NAMES]... [--metadata K=V]... [--allow HOSTS] [--preset NAME] [--vcpus N] [--memory SIZE] [--disk SIZE] [--json] [--url URL]"

func cmdCreate(args []string) error {
	fs := cliFlagSet("create")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	template := fs.String("template", "base", "template name (default with --agent-auth: "+agentTemplate+")")
	timeout := fs.Duration("timeout", 0, "sandbox lifetime, e.g. 30m or 2h (0 = no expiry)")
	var envFlags, metaFlags cliKVFlag
	fs.Var(&envFlags, "e", "environment variable KEY=VALUE (repeatable)")
	fs.Var(&metaFlags, "metadata", "metadata KEY=VALUE (repeatable)")
	var allow allowFlags
	allow.register(fs, "hosts the sandbox may reach (default: what the API key or the server says)")
	var more sandboxFlags
	more.register(fs)
	var agentAuth cliKVFlag
	fs.Var(&agentAuth, "agent-auth", "coding agents to start logged in, after sp agent login ("+agentNames()+"), comma-separated, repeatable")
	jsonOut := fs.Bool("json", false, "print the full sandbox as JSON")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, createUsage)
		fmt.Fprintln(cliErr, "Prints only the sandbox id unless --json is set.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(createUsage)
	}
	if *timeout < 0 {
		return errors.New("--timeout must not be negative")
	}
	timeoutSec := 0
	if *timeout > 0 {
		if *timeout < time.Second {
			return errors.New("--timeout must be at least 1s")
		}
		timeoutSec = int(*timeout / time.Second)
	}
	env, err := cliParseKV(envFlags, "-e")
	if err != nil {
		return err
	}
	if env, err = more.vars(env); err != nil {
		return err
	}
	names, err := more.names()
	if err != nil {
		return err
	}
	agents, err := listFlag("--agent-auth", agentAuth)
	if err != nil {
		return err
	}
	if len(agents) > 0 {
		if err := authbundle.CheckNames(agents); err != nil {
			return fmt.Errorf("--agent-auth: %w", err)
		}
		given := false
		fs.Visit(func(f *flag.Flag) { given = given || f.Name == "template" })
		if !given {
			*template = agentTemplate
		}
	}
	meta, err := cliParseKV(metaFlags, "--metadata")
	if err != nil {
		return err
	}
	var egress *proto.EgressPolicy
	if allow.given() {
		hosts, err := allow.domains()
		if err != nil {
			return err
		}
		egress = &proto.EgressPolicy{AllowDomains: hosts}
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if len(names) > 0 {
		list, err := c.ListSecrets(ctx)
		if err != nil {
			return cliError(base, err)
		}
		if egress == nil {
			egress = &proto.EgressPolicy{AllowDomains: []string{}}
		}
		if egress.Credentials, egress.AllowDomains, err = attach(names, list, env, egress.AllowDomains); err != nil {
			return sanitizeError(err)
		}
	}
	req := proto.CreateSandboxRequest{
		Template:   *template,
		Env:        env,
		TimeoutSec: timeoutSec,
		Metadata:   meta,
		Egress:     egress,
		AgentAuth:  agents,
		VCPUs:      more.vcpus,
		MemoryMiB:  more.memory,
		DiskMiB:    more.disk,
	}
	sb, err := c.CreateSandbox(ctx, req)
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, sb)
	}
	_, err = fmt.Fprintln(cliOut, sanitizeCell(sb.ID))
	return err
}

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/proto"
)

// agentTemplate has the coding agents.
const agentTemplate = "coding-agent"

const createUsage = "usage: sp create [--template NAME | --snapshot NAME] [--name N] [--timeout D] [--queue D] [-e K=V]... [--env-file PATH]... [--secret NAMES]... [--agent-auth NAMES]... [--preview-auth public|token] [--metadata K=V]... [--allow HOSTS] [--preset NAME] [--vcpus N] [--memory SIZE] [--disk SIZE] [--volume NAME:/PATH] [--service NAME=PATH[:PORT]]... [--setup-file PATH] [--devcontainer [PATH]] [--upload] [--ingress PORT] [--json] [--url URL]"

const codeUsage = "usage: sp code [--timeout D] [--allow HOSTS] [flags of sp create]"

// codePreset has the hosts of an `sp code` sandbox.
const codePreset = "coding-agent"

func cmdCreate(args []string) error { return createCommand("create", args) }

// cmdCode is `sp code`: sp create with the template and the hosts that coding
// agents and editors over SSH need, which then says how to get in.
func cmdCode(args []string) error { return createCommand("code", args) }

func createCommand(name string, args []string) error {
	code := name == "code"
	fs := cliFlagSet(name)
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	defTemplate, about := "", "template name (default: what the server says; with --agent-auth: "+agentTemplate+")"
	allowAbout := "hosts the sandbox may reach (default: what the API key or the server says)"
	usage := createUsage
	if code {
		defTemplate, about, usage = agentTemplate, "template name", codeUsage
		allowAbout = "more hosts the sandbox may reach, on top of --preset " + codePreset
	}
	template := fs.String("template", defTemplate, about)
	from := fs.String("snapshot", "", "start from this snapshot, a name or an id, in the place of a template (see sp snapshot)")
	label := fs.String("name", "", "what to call it, for people; sp ls shows it")
	timeout := fs.Duration("timeout", 0, "sandbox lifetime, e.g. 30m or 2h (0 = no expiry)")
	queue := fs.Duration("queue", 0, "with as many sandboxes as allowed: wait up to this long for a free place, 1m to 24h (0 = fail)")
	ingress := fs.Int("ingress", 0, "give it a Unix socket on its server that leads to this port of it, for a reverse proxy there")
	var envFlags, metaFlags cliKVFlag
	fs.Var(&envFlags, "e", "environment variable KEY=VALUE (repeatable)")
	fs.Var(&metaFlags, "metadata", "metadata KEY=VALUE (repeatable)")
	var allow allowFlags
	allow.register(fs, allowAbout)
	var more sandboxFlags
	more.register(fs)
	var volumeFlags cliKVFlag
	fs.Var(&volumeFlags, "volume", "mount this volume of sp volume, as `NAME:/PATH`: its files stay when the sandbox goes")
	var agentAuth cliKVFlag
	fs.Var(&agentAuth, "agent-auth", "coding agents to start logged in, each as AGENT or AGENT=ACCOUNT ("+strings.Join(authbundle.AllAgents(), ", ")+"; see sp agent ls), comma-separated, repeatable")
	previewAuth := fs.String("preview-auth", "", "who can open its previews: public (whoever has the address) or token (only with a link of sp preview) (default: what the template says)")
	var services []proto.SandboxService
	fs.Func("service", "a service of the server, by the name it has there, as a Unix socket at PATH in the sandbox: NAME=PATH, or NAME=PATH:PORT for that port of 127.0.0.1 too (repeatable)", func(s string) error {
		sv, err := parseService(s)
		services = append(services, sv)
		return err
	})
	setupFile := fs.String("setup-file", "", "script of at most 64 KiB to run in the new sandbox, as root; if it fails, the sandbox is deleted")
	var devFlag optionalValue
	fs.Var(&devFlag, "devcontainer", "configure the sandbox from a devcontainer.json: a `file`, a folder that has one, or nothing for the current folder")
	upload := fs.Bool("upload", false, "with --devcontainer: copy its project to the workspace folder before its commands run")
	jsonOut := fs.Bool("json", false, "print the full sandbox as JSON")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, usage)
		if code {
			fmt.Fprintln(cliErr, "Creates a sandbox with Claude Code, Codex and SSH, and says how to open it.")
		}
		fmt.Fprintln(cliErr, "Prints only the sandbox id unless --json is set.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, joinValue(args, "devcontainer")); done || err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(usage)
	}
	if code {
		allow.preset = append(allow.preset, codePreset)
	}
	var prepare setup
	if *setupFile != "" {
		var err error
		if prepare.script, err = readSetupFile(*setupFile); err != nil {
			return err
		}
	}
	if *upload && !devFlag.given {
		return errors.New("--upload goes with --devcontainer: sp cp -r copies files to any sandbox")
	}
	if devFlag.given {
		var err error
		if prepare.dev, err = readDevcontainer(devFlag.value); err != nil {
			return err
		}
		prepare.upload = *upload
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
	queueSec, err := queueSeconds(*queue)
	if err != nil {
		return err
	}
	if *queue != 0 && (code || *setupFile != "" || devFlag.given) {
		return errors.New("--queue can't be used with sp code, --setup-file or --devcontainer: they need a sandbox that runs")
	}
	env, err := cliParseKV(envFlags, "-e")
	if err != nil {
		return err
	}
	if env, err = more.vars(env); err != nil {
		return err
	}
	given := func(name string) (yes bool) {
		fs.Visit(func(f *flag.Flag) { yes = yes || f.Name == name })
		return yes
	}
	if prepare.dev != nil {
		env = prepare.dev.vars(env)
		if given("template") || code || len(agentAuth) > 0 {
			prepare.dev.template = "" // these need theirs
		} else {
			*template = prepare.dev.template
		}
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
		if err := authbundle.CheckAuth(agents); err != nil {
			return fmt.Errorf("--agent-auth: %w", err)
		}
		if !given("template") && *from == "" {
			*template = agentTemplate
		}
	}
	if *from != "" {
		if given("template") {
			return errors.New("--snapshot can't be used with --template")
		}
		*template = ""
	}
	if given("preview-auth") && *previewAuth != "public" && *previewAuth != "token" {
		return errors.New("--preview-auth must be public or token")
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
	volumes, err := parseVolumes(volumeFlags)
	if err != nil {
		return err
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if *from != "" {
		// A server from before snapshots would create a sandbox without it.
		if _, err := c.GetSnapshot(ctx, *from); err != nil {
			return cliError(base, err)
		}
	}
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
		PreviewAuth: *previewAuth,
		Template:    *template,
		Snapshot:    *from,
		Name:        *label,
		Env:         env,
		TimeoutSec:  timeoutSec,
		Metadata:    meta,
		Egress:      egress,
		AgentAuth:   agents,
		VCPUs:       more.vcpus,
		MemoryMiB:   more.memory,
		DiskMiB:     more.disk,
		QueueSec:    queueSec,
		Volumes:     volumes,
		Services:    services,
	}
	if given("ingress") {
		if *ingress < 1 || *ingress > 65535 {
			return errors.New("--ingress must be a port from 1 to 65535")
		}
		req.Ingress = &proto.IngressRequest{Port: *ingress}
	}
	if prepare.dev != nil {
		prepare.dev.resize(&req)
		prepare.dev.sayNotes(prepare.upload)
	}
	sb, err := c.CreateSandbox(ctx, req)
	if err != nil {
		err = nameTemplates(ctx, base, c, err)
		if code || prepare.dev != nil {
			err = codeError(err)
		}
		return cliError(base, err)
	}
	sayQueued(cliErr, sb)
	sayIngress(cliErr, sb)
	if err := prepare.run(base, c, sb); err != nil {
		return err
	}
	if *jsonOut {
		err = writeJSON(cliOut, sb)
	} else {
		_, err = fmt.Fprintln(cliOut, sanitizeCell(sb.ID))
	}
	if err != nil || !code {
		return err
	}
	return codeReady(ctx, base, c, sb)
}

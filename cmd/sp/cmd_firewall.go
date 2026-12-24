package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

const (
	firewallUsage    = "usage: sp firewall get <id> | set <id> [flags]"
	firewallGetUsage = "usage: sp firewall get [--json] [--url URL] <id>"
	firewallSetUsage = "usage: sp firewall set [--allow HOSTS] [--preset NAME] | [--add HOSTS] [--remove HOSTS] [--json] [--url URL] <id>"
)

func cmdFirewall(args []string) error {
	if len(args) == 0 {
		return errors.New(firewallUsage)
	}
	switch args[0] {
	case "get":
		return cmdFirewallGet(args[1:])
	case "set":
		return cmdFirewallSet(args[1:])
	case "-h", "--help":
		fmt.Fprintln(cliErr, firewallUsage)
		return nil
	default:
		return fmt.Errorf("unknown firewall command %q (want get or set)", args[0])
	}
}

func cmdFirewallGet(args []string) error {
	fs := cliFlagSet("firewall get")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	jsonOut := fs.Bool("json", false, "print the policy as JSON")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, firewallGetUsage)
		fmt.Fprintln(cliErr, "Shows what a sandbox may reach. The values of its credentials are never shown.")
		cliPrintDefaults(fs)
	}
	id, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if id == "" {
		return errors.New(firewallGetUsage)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	info, err := c.GetEgress(context.Background(), id)
	if err != nil {
		return cliError(base, err)
	}
	return printEgress(info, *jsonOut)
}

func cmdFirewallSet(args []string) error {
	fs := cliFlagSet("firewall set")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	jsonOut := fs.Bool("json", false, "print the new policy as JSON")
	var list allowFlags
	list.register(fs, "replace the allowlist with these hosts")
	var add, remove cliKVFlag
	fs.Var(&add, "add", "hosts to add to the allowlist, comma-separated, repeatable")
	fs.Var(&remove, "remove", "hosts to take off the allowlist, comma-separated, repeatable")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, firewallSetUsage)
		fmt.Fprintln(cliErr, "Changes the allowlist of a live sandbox at once. The rest of its policy stays.")
		cliPrintDefaults(fs)
	}
	id, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	edit := add != nil || remove != nil
	if id == "" || !edit && !list.given() {
		return errors.New(firewallSetUsage)
	}
	if edit && list.given() {
		return errors.New("--allow and --preset replace the allowlist, --add and --remove change it: use one or the other")
	}
	hosts, err := list.domains()
	if err != nil {
		return err
	}
	added, err := hostList("--add", add)
	if err != nil {
		return err
	}
	removed, err := hostList("--remove", remove)
	if err != nil {
		return err
	}
	if edit && len(added)+len(removed) == 0 {
		return errors.New("--add and --remove need a host")
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if edit {
		info, err := c.GetEgress(ctx, id)
		if err != nil {
			return cliError(base, err)
		}
		if hosts, err = editHosts(info.AllowDomains, added, removed); err != nil {
			return err
		}
	}
	info, err := c.PatchEgress(ctx, id, proto.EgressPatch{AllowDomains: &hosts})
	if err != nil {
		return cliError(base, err)
	}
	for _, h := range removed {
		if allows(info.AllowDomains, h) {
			fmt.Fprintf(cliErr, "warning: %s is still allowed by another entry\n", h)
		}
	}
	return printEgress(info, *jsonOut)
}

// editHosts takes removed off cur, then adds added. A host that isn't there is
// an error: what was meant may still be open.
func editHosts(cur, added, removed []string) ([]string, error) {
	out := append([]string{}, cur...)
	for _, h := range removed {
		n := len(out)
		out = slices.DeleteFunc(out, func(have string) bool { return sameHost(have, h) })
		if len(out) == n {
			return nil, fmt.Errorf("--remove: %q is not an entry of the allowlist; nothing was changed", h)
		}
	}
	return addHosts(out, added), nil
}

// cliConnect returns the gateway's URL and a client for it.
func cliConnect(urlFlag string) (string, *client.Client, error) {
	base, key, err := cliResolveConn(urlFlag)
	if err != nil {
		return "", nil, err
	}
	c, err := cliNewClient(base, key)
	return base, c, err
}

func printEgress(info proto.EgressInfo, jsonOut bool) error {
	if jsonOut {
		return writeJSON(cliOut, info)
	}
	private := "as its node is set (blocked by default)"
	if info.BlockPrivate != nil {
		private = "allowed"
		if *info.BlockPrivate {
			private = "blocked"
		}
	}
	creds := make([]string, len(info.Credentials))
	for i, c := range info.Credentials {
		creds[i] = c.Domain + " (" + c.Header + ")"
		if c.AllowHTTP {
			creds[i] = c.Domain + " (" + c.Header + ", also over http)"
		}
	}
	tw := tabwriter.NewWriter(cliOut, 0, 4, 2, ' ', 0)
	row := func(name string, list []string, none string) {
		v := none
		if len(list) > 0 {
			v = strings.Join(list, ", ")
		}
		fmt.Fprintf(tw, "%s:\t%s\n", name, sanitizeCell(v))
	}
	row("allow", info.AllowDomains, "nothing")
	row("credentials", creds, "none")
	row("private addresses", nil, private)
	if len(info.UpgradeHTTPS) > 0 {
		row("http to https", info.UpgradeHTTPS, "")
	}
	if info.InterceptTLS {
		row("https intercepted", nil, "yes")
	}
	return tw.Flush()
}

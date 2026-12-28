package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

const accessUse = `usage: sp access ls [--json] [--all] [--sandbox ID]
       sp access approve [-y] <id>...
       sp access deny <id>...
An agent asks with the MCP tool request_access when Safepit blocked a host;
approving adds the hosts to the allowlist of its sandbox. All of them take
--url URL, the gateway.`

// cmdAccess shows and decides what agents asked to reach.
func cmdAccess(args []string) error {
	if len(args) == 0 {
		return errors.New(accessUse)
	}
	name, args := args[0], args[1:]
	switch name {
	case "ls", "approve", "deny":
	case "-h", "--help", "help":
		fmt.Fprintln(cliErr, accessUse)
		return nil
	default:
		return fmt.Errorf("unknown access command %q\n%s", name, accessUse)
	}
	fs := cliFlagSet("access " + name)
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	var jsonOut, all, yes bool
	var sandbox string
	switch name {
	case "ls":
		fs.BoolVar(&jsonOut, "json", false, "print JSON")
		fs.BoolVar(&all, "all", false, "the decided ones too, not only those waiting")
		fs.StringVar(&sandbox, "sandbox", "", "only those of this sandbox")
	case "approve":
		fs.BoolVar(&yes, "y", false, "approve without asking")
	}
	fs.Usage = func() {
		fmt.Fprintln(cliErr, accessUse)
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if name == "ls" && fs.NArg() != 0 || name != "ls" && fs.NArg() == 0 {
		return errors.New(accessUse)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if name == "ls" {
		state := proto.AccessPending
		if all {
			state = ""
		}
		list, err := c.ListAccessRequests(ctx, state, sandbox)
		if err != nil {
			return cliError(base, err)
		}
		return printAccessRequests(list, jsonOut, all)
	}
	ids := fs.Args()
	if name == "approve" && !yes {
		if err := confirmAccess(ctx, base, c, ids); err != nil {
			return err
		}
	}
	var failed []error
	for _, id := range ids {
		var ar proto.AccessRequest
		if name == "approve" {
			ar, err = c.ApproveAccess(ctx, id)
		} else {
			ar, err = c.DenyAccess(ctx, id)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", sanitizeCell(id), cliError(base, err)))
			continue
		}
		if name == "approve" {
			fmt.Fprintf(cliOut, "approved %s: %s may now reach %s\n", sanitizeCell(ar.ID), sanitizeCell(ar.SandboxID), sanitizeCell(strings.Join(ar.Hosts, ", ")))
		} else {
			fmt.Fprintf(cliOut, "denied %s: %s still can't reach %s\n", sanitizeCell(ar.ID), sanitizeCell(ar.SandboxID), sanitizeCell(strings.Join(ar.Hosts, ", ")))
		}
	}
	return errors.Join(failed...)
}

// confirmAccess shows what approving ids opens, and asks. The reason is the
// agent's: it is shown as such, escaped.
func confirmAccess(ctx context.Context, base string, c *client.Client, ids []string) error {
	list, err := c.ListAccessRequests(ctx, proto.AccessPending, "")
	if err != nil {
		return cliError(base, err)
	}
	for _, id := range ids {
		i := slices.IndexFunc(list, func(ar proto.AccessRequest) bool { return ar.ID == id })
		if i < 0 {
			return fmt.Errorf("%s: no access request of that id is waiting (sp access ls --all shows them all)", sanitizeCell(id))
		}
		ar := list[i]
		fmt.Fprintf(cliErr, "%s: let sandbox %s reach %s\n", sanitizeCell(ar.ID), sanitizeCell(ar.SandboxID), sanitizeCell(strings.Join(ar.Hosts, ", ")))
		if ar.Reason != "" {
			fmt.Fprintf(cliErr, "  the agent says: %s\n", sanitizeCell(ar.Reason))
		}
	}
	return askYes("Approve? [y/N] ")
}

// maxReasonCell is how much of a reason the table shows.
const maxReasonCell = 60

func printAccessRequests(list []proto.AccessRequest, asJSON, all bool) error {
	if asJSON {
		return writeJSON(cliOut, list)
	}
	if len(list) == 0 {
		if all {
			fmt.Fprintln(cliErr, "No access requests.")
		} else {
			fmt.Fprintln(cliErr, "No access requests are waiting.")
		}
		return nil
	}
	now := time.Now()
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSANDBOX\tSTATE\tAGE\tHOSTS\tREASON (THE AGENT'S WORDS)")
	for _, ar := range list {
		reason := ar.Reason
		if utf8.RuneCountInString(reason) > maxReasonCell {
			reason = string([]rune(reason)[:maxReasonCell-1]) + "…"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", sanitizeCell(ar.ID), sanitizeCell(ar.SandboxID), sanitizeCell(ar.State),
			now.Sub(ar.CreatedAt).Round(time.Second), sanitizeCell(strings.Join(ar.Hosts, ",")), sanitizeCell(reason))
	}
	return tw.Flush()
}

// ---- sp exec ----

// blockedLookup bounds the question sp exec asks after a command that failed.
const blockedLookup = 2 * time.Second

// blockedAfterExec is called before a command of sp exec starts; what it
// returns, once the command ended with code, says on stderr which hosts the
// egress policy blocked meanwhile, and how to allow them. Nothing is said when
// the command succeeded or the server can't tell.
func blockedAfterExec(c *client.Client, id string) func(code int) {
	start := time.Now()
	return func(code int) {
		if code == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), blockedLookup)
		defer cancel()
		list, err := c.EgressBlocked(ctx, id, time.Since(start)+time.Second)
		if err != nil || len(list) == 0 {
			return
		}
		var names, hosts []string
		for _, h := range list {
			name := sanitizeCell(h.Host)
			if h.Port > 0 {
				name = fmt.Sprintf("%s:%d", name, h.Port)
			}
			names = append(names, name)
			if !slices.Contains(hosts, sanitizeCell(h.Host)) {
				hosts = append(hosts, sanitizeCell(h.Host))
			}
		}
		fmt.Fprintf(cliErr, "sp: Safepit blocked %s while the command ran (it, or another process of the sandbox); they are not allowed for this sandbox.\n",
			strings.Join(names, ", "))
		fmt.Fprintf(cliErr, "sp: to allow them: sp firewall set --add %s %s\n", strings.Join(hosts, ","), sanitizeCell(id))
	}
}

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"text/tabwriter"
	"time"
)

func cmdLs(args []string) error {
	fs := cliFlagSet("ls")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	jsonOut := fs.Bool("json", false, "print the sandboxes as JSON")
	quiet := fs.Bool("q", false, "print only sandbox ids, one per line")
	var metaFlags cliKVFlag
	fs.Var(&metaFlags, "meta", "only those with this metadata, KEY=VALUE (repeatable: all of them)")
	const use = "usage: sp ls [--meta K=V]... [--json | -q] [--url URL]"
	fs.Usage = func() {
		fmt.Fprintln(cliErr, use)
		fmt.Fprintln(cliErr, "Lists your sandboxes.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(use)
	}
	if *jsonOut && *quiet {
		return errors.New("choose one of --json and -q")
	}
	meta, err := cliParseKV(metaFlags, "--meta")
	if err != nil {
		return err
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	list, err := c.ListSandboxesWith(context.Background(), meta)
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, list)
	}
	if *quiet {
		for _, sb := range list {
			if _, err := fmt.Fprintln(cliOut, sanitizeCell(sb.ID)); err != nil {
				return err
			}
		}
		return nil
	}
	now := time.Now()
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATE\tTEMPLATE\tNODE\tAGE\tEXPIRES\tNAME")
	for _, sb := range list {
		expires := "-"
		if sb.ExpiresAt != nil {
			expires = humanUntil(sb.ExpiresAt.Sub(now))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			sanitizeCell(sb.ID),
			sanitizeCell(sb.State),
			sanitizeCell(sb.Template),
			sanitizeCell(sb.NodeID),
			humanDuration(now.Sub(sb.CreatedAt)),
			expires,
			cmp.Or(sanitizeCell(sb.Name), "-"))
	}
	return tw.Flush()
}

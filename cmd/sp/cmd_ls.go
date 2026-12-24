package main

import (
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
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp ls [--json | -q] [--url URL]")
		fmt.Fprintln(cliErr, "Lists your sandboxes.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: sp ls [--json | -q] [--url URL]")
	}
	if *jsonOut && *quiet {
		return errors.New("choose one of --json and -q")
	}
	base, key, err := cliResolveConn(*urlFlag)
	if err != nil {
		return err
	}
	c, err := cliNewClient(base, key)
	if err != nil {
		return err
	}
	list, err := c.ListSandboxes(context.Background())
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
	fmt.Fprintln(tw, "ID\tSTATE\tTEMPLATE\tNODE\tAGE\tEXPIRES")
	for _, sb := range list {
		expires := "-"
		if sb.ExpiresAt != nil {
			expires = humanUntil(sb.ExpiresAt.Sub(now))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			sanitizeCell(sb.ID),
			sanitizeCell(sb.State),
			sanitizeCell(sb.Template),
			sanitizeCell(sb.NodeID),
			humanDuration(now.Sub(sb.CreatedAt)),
			expires)
	}
	return tw.Flush()
}

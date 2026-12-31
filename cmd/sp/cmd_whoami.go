package main

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"text/tabwriter"

	"github.com/Danutu89/safepit/internal/proto"
)

const whoamiUsage = "usage: sp whoami [--json] [--url URL]"

// whoami is what `sp whoami --json` prints. The key itself is nowhere in it.
type whoami struct {
	URL string `json:"url"`
	// SSH is the server that URL is a loopback address of, when it is reached
	// only through SSH.
	SSH string `json:"ssh,omitempty"`
	proto.Me
}

func cmdWhoami(args []string) error {
	fs, urlFlag := apiFlags("whoami", whoamiUsage,
		"Shows which server sp talks to, the name of the API key it uses and what that key may do.",
		"It never prints the key.")
	jsonOut := fs.Bool("json", false, "print it as JSON")
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	dest, err := cliResolveSSH(*urlFlag)
	if err != nil {
		return err
	}
	me, err := c.Me(context.Background())
	if noRoute(err) {
		return fmt.Errorf("the server at %s is older than sp whoami and can't tell what the key may do; sp ls shows whether the key works", base)
	}
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, whoami{base, dest, me})
	}
	server := base
	if dest != "" {
		server += " on " + dest + ", through SSH"
	}
	limits := "none: every sandbox of " + me.OwnerID
	if me.Limits != nil {
		limits = policyText(me.Limits)
	}
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	rows := [][2]string{
		{"server", server},
		{"version", me.Version},
		{"owner", me.OwnerID},
		{"key", cmp.Or(me.KeyName, "(no name)") + " (" + me.KeyID + ")"},
		{"limits", limits},
		{"sandboxes", fmt.Sprint(me.Sandboxes)},
	}
	if me.Region != "" {
		rows = slices.Insert(rows, 1, [2]string{"region", me.Region})
	}
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\n", r[0], sanitizeCell(r[1]))
	}
	return tw.Flush()
}

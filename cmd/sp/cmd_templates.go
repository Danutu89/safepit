package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

const templatesUsage = "usage: sp templates [--json] [--url URL]"

func cmdTemplates(args []string) error {
	fs, urlFlag := apiFlags("templates", templatesUsage, "Lists what sp create --template can start a sandbox from.")
	jsonOut := fs.Bool("json", false, "print the templates as JSON")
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
	list, err := c.ListTemplates(context.Background())
	if noRoute(err) {
		return fmt.Errorf("the server at %s is older than sp templates; %s/llms.txt has its templates", base, base)
	}
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		if list == nil {
			list = []proto.TemplateInfo{}
		}
		return writeJSON(cliOut, list)
	}
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TEMPLATE\tCPUS\tMEMORY\tDISK\tDESCRIPTION")
	for _, t := range list {
		disk, about := "-", t.Description
		if t.DiskMiB > 0 {
			disk = fmt.Sprintf("%d MiB", t.DiskMiB)
		}
		if t.Default {
			about = strings.TrimSpace(about + " (default)")
		}
		if t.Installed != nil && !*t.Installed {
			about = strings.TrimSpace(about + " (not installed)")
		}
		fmt.Fprintf(tw, "%s\t%d\t%d MiB\t%s\t%s\n", sanitizeCell(t.ID), t.VCPUs, t.MemoryMiB, disk, sanitizeCell(about))
	}
	return tw.Flush()
}

// noRoute reports whether err says that the server doesn't have a route which
// has nothing else to answer 404 about: it is older than this sp.
func noRoute(err error) bool {
	var ae *client.APIError
	return errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound
}

// nameTemplates adds the templates that the server has to its error about one
// that it doesn't have.
func nameTemplates(ctx context.Context, base string, c *client.Client, err error) error {
	var ae *client.APIError
	if !errors.As(err, &ae) || !strings.HasPrefix(ae.Message, "unknown template ") {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	list, _ := c.ListTemplates(ctx) // without it, the page has them
	more := *ae
	var names []string
	for _, t := range list {
		if t.Installed == nil || *t.Installed {
			names = append(names, t.ID)
		}
	}
	if len(names) == 0 {
		more.Message += "; the server's templates are in " + base + "/llms.txt"
		return &more
	}
	if !slices.ContainsFunc(names, func(n string) bool { return !strings.Contains(ae.Message, n) }) {
		return err // the server has said it
	}
	more.Message += "; this server has " + strings.Join(names, ", ")
	return &more
}

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/proto"
)

// unitDataDirs are those of the systemd units. Tests replace them.
var unitDataDirs = []string{"/var/lib/safepit", "/var/lib/safepit-node"}

// runningDataDir is dir, or that of a unit when only there a server runs: root's
// own ~/.safepit is hardly ever what sudo sp server status is about.
func runningDataDir(dir string) string {
	if names, _ := handover.Instances(dir); len(names) > 0 {
		return dir
	}
	for _, d := range unitDataDirs {
		if names, _ := handover.Instances(d); len(names) > 0 {
			return d
		}
	}
	return dir
}

func flagGiven(fs *flag.FlagSet, name string) (given bool) {
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == name })
	return given
}

// printInstallation is sp server status --all. Any gateway on dataDir can
// answer; names are what runs there.
func printInstallation(ctx context.Context, dataDir string, names []string, asJSON bool) error {
	err := fmt.Errorf("no server runs on %s", dataDir)
	for _, name := range names {
		in, e := app.ReadInstallation(ctx, dataDir, name)
		if errors.Is(e, handover.ErrNoServer) {
			continue
		}
		if e != nil {
			err = e
			continue
		}
		if asJSON {
			enc := json.NewEncoder(cliOut)
			enc.SetIndent("", "  ")
			return enc.Encode(in)
		}
		writeInstallation(cliOut, in)
		return nil
	}
	return err
}

func writeInstallation(w io.Writer, in *app.Installation) {
	newest := ""
	for _, g := range in.Gateways {
		if !g.Draining { // after a way back it is the newer one that drains
			newest = newer(newest, g.Version)
		}
	}
	for _, n := range in.Nodes {
		newest = newer(newest, n.Version)
	}
	var gateways, nodes []string // that are left
	draining := 0

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "GATEWAY\tVERSION\tSTATE\tSINCE\tHOST\tINSTANCE")
	for _, g := range in.Gateways {
		state := "serves"
		if g.Draining {
			state = "draining"
			draining++
		} else if g.Version != newest {
			gateways = append(gateways, sanitizeCell(cmp.Or(g.ID, g.Instance)))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", sanitizeCell(cmp.Or(g.ID, "-")), sanitizeCell(cmp.Or(g.Version, "not known")), state,
			g.Since.Local().Format(time.DateTime), sanitizeCell(cmp.Or(g.Host, "-")), sanitizeCell(cmp.Or(g.Instance, "-")))
		for _, o := range g.Old {
			fmt.Fprintf(tw, "  pid %d\t%s\tdraining\t\t\tstill open: %s\n", o.PID, sanitizeCell(o.Version), cmp.Or(counts(o.Open), "only idle connections"))
		}
	}
	tw.Flush()
	fmt.Fprintln(w)
	fmt.Fprintln(tw, "NODE\tVERSION\tSTATE\tLAST HEARTBEAT\tSANDBOXES")
	for _, n := range in.Nodes {
		state := n.State
		if n.Cordoned {
			state += ", cordoned"
		}
		if n.State != proto.NodeRevoked && n.Version != newest {
			nodes = append(nodes, sanitizeCell(n.ID))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\n", sanitizeCell(n.ID), sanitizeCell(cmp.Or(n.Version, "-")), sanitizeCell(state),
			n.LastHeartbeat.Local().Format(time.DateTime), n.Sandboxes)
	}
	tw.Flush()
	fmt.Fprintln(w)

	var left []string
	if len(gateways) > 0 {
		left = append(left, fmt.Sprintf("%s (%s)", countNoun(len(gateways), "gateway"), strings.Join(gateways, ", ")))
	}
	if len(nodes) > 0 {
		left = append(left, fmt.Sprintf("%s (%s)", countNoun(len(nodes), "node"), strings.Join(nodes, ", ")))
	}
	line := "everything runs " + sanitizeCell(newest)
	if len(left) > 0 {
		line = "left to upgrade to " + sanitizeCell(newest) + ": " + strings.Join(left, ", ")
	}
	switch draining {
	case 0:
	case 1:
		line += "; 1 gateway still drains"
	default:
		line += fmt.Sprintf("; %d gateways still drain", draining)
	}
	fmt.Fprintln(w, line)
}

func newer(a, b string) string {
	if a == "" || b != "" && compareVersions(b, a) > 0 {
		return b
	}
	return a
}

func countNoun(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

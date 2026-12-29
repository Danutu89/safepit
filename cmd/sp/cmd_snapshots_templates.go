package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// cmdPruneTemplates deletes the template snapshots of an S3 store that no node
// needed for a while. The next node that would have taken one makes its own.
func cmdPruneTemplates(args []string) error {
	fs := flag.NewFlagSet("snapshots prune-templates", flag.ExitOnError)
	spec := fs.String("snapshots", "", "the store, as given to the nodes: s3://bucket/prefix?endpoint=…&region=…")
	olderThan := fs.Duration("older-than", 7*24*time.Hour, "leave snapshots that a node published or took in this time (at least 24h)")
	del := fs.Bool("delete", false, "delete the unused snapshots (default: only list)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: sp snapshots prune-templates --snapshots s3://… [--older-than 168h] [--delete]\n\n"+
			"Lists the template snapshots that nodes share in an S3 store, and with --delete\n"+
			"removes those that no node published or took for that long, and what uploads that\n"+
			"stopped half way left behind. The nodes may keep running.\n"+
			"Reads AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY.")
		fs.PrintDefaults()
	}
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	if !strings.HasPrefix(*spec, "s3://") {
		return errors.New("--snapshots: want the s3:// URL of the store; a disk store has no shared template snapshots")
	}
	st, err := snapshot.Open(*spec, "") // no data directory: the cache of a running node is not ours
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	found, err := st.(*snapshot.S3).PruneTemplates(ctx, snapshot.PruneOptions{OlderThan: *olderThan, Delete: *del})
	count, size := map[string]int{}, map[string]int64{}
	if len(found) > 0 {
		tw := tabwriter.NewWriter(cliOut, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "TEMPLATE SNAPSHOT\tSIZE\tLAST USED\tSTATE")
		for _, t := range found {
			count[t.State]++
			size[t.State] += t.Bytes
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", t.ID[:12], mebibytes(t.Bytes), t.LastUsed.UTC().Format(time.RFC3339), t.State)
		}
		tw.Flush()
	}
	if err != nil {
		return err
	}
	switch n := count[snapshot.BaseUnused]; {
	case *del:
		fmt.Fprintf(cliOut, "deleted %d template snapshot(s), %s\n", count[snapshot.BaseDeleted], mebibytes(size[snapshot.BaseDeleted]))
	case n > 0:
		fmt.Fprintf(cliOut, "%d unused template snapshot(s), %s; delete them with --delete\n", n, mebibytes(size[snapshot.BaseUnused]))
	default:
		fmt.Fprintln(cliOut, "no unused template snapshots")
	}
	return nil
}

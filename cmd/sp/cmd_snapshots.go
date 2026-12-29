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

func cmdSnapshots(args []string) error {
	const use = "usage: sp snapshots prune-images|prune-templates --snapshots s3://… [--older-than 168h] [--delete]"
	if len(args) == 0 {
		return errors.New(use)
	}
	if isHelp(args[0]) {
		fmt.Fprintln(cliErr, use)
		return nil
	}
	switch args[0] {
	case "prune-images":
		return cmdPruneImages(args[1:])
	case "prune-templates":
		return cmdPruneTemplates(args[1:])
	}
	return fmt.Errorf("unknown snapshots command %q (want prune-images or prune-templates)", args[0])
}

// cmdPruneImages deletes the template images that no snapshot in an S3 store
// uses any more. Nothing runs it by itself: it can't tell whether a node from
// before image marks still writes to the bucket.
func cmdPruneImages(args []string) error {
	fs := flag.NewFlagSet("snapshots prune-images", flag.ExitOnError)
	spec := fs.String("snapshots", "", "the store, as given to the nodes: s3://bucket/prefix?endpoint=…&region=…")
	olderThan := fs.Duration("older-than", 7*24*time.Hour, "leave images that a node used in this time (at least 24h)")
	del := fs.Bool("delete", false, "delete the unused images (default: only list)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: sp snapshots prune-images --snapshots s3://… [--older-than 168h] [--delete]\n\n"+
			"Lists the template images in an S3 snapshot store, and with --delete removes those\n"+
			"that no snapshot of any sandbox names. The nodes may keep running, but every node\n"+
			"that writes to the store must have this version of sp or a later one.\n"+
			"Reads AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY.")
		fs.PrintDefaults()
	}
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	if !strings.HasPrefix(*spec, "s3://") {
		return errors.New("--snapshots: want the s3:// URL of the store; a disk store keeps no template images")
	}
	st, err := snapshot.Open(*spec, "") // no data directory: the cache of a running node is not ours
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	images, err := st.(*snapshot.S3).PruneBases(ctx, snapshot.PruneOptions{OlderThan: *olderThan, Delete: *del})
	if len(images) > 0 {
		tw := tabwriter.NewWriter(cliOut, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "IMAGE\tSIZE\tLAST USED\tSTATE")
		for _, im := range images {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", im.ID[:12], mebibytes(im.Bytes), im.LastUsed.UTC().Format(time.RFC3339), im.State)
		}
		tw.Flush()
	}
	if err != nil {
		return err
	}
	var unused, deleted int
	var size int64
	for _, im := range images {
		switch im.State {
		case snapshot.BaseUnused:
			unused++
			size += im.Bytes
		case snapshot.BaseDeleted:
			deleted++
			size += im.Bytes
		}
	}
	switch {
	case *del:
		fmt.Fprintf(cliOut, "deleted %d image(s), %s\n", deleted, mebibytes(size))
	case unused > 0:
		fmt.Fprintf(cliOut, "%d unused image(s), %s; delete them with --delete\n", unused, mebibytes(size))
	default:
		fmt.Fprintln(cliOut, "no unused images")
	}
	return nil
}

func mebibytes(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

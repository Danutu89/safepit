package main

import (
	"flag"
	"fmt"

	"github.com/Danutu89/safepit/internal/node"
)

// cmdNodeStopSandboxes stops the Firecracker VMs that a stopped node left
// running for its next start: before an uninstall, or to start afresh.
func cmdNodeStopSandboxes(args []string) error {
	fs := flag.NewFlagSet("node stop-sandboxes", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "the data directory of the stopped node")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: sp node stop-sandboxes [--data-dir DIR]\n\n"+
			"Stops the sandboxes that a node left running when it stopped, which its next\n"+
			"start would take back. Stop the node first. Their gateway marks them lost.")
		fs.PrintDefaults()
	}
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	n, err := node.StopSandboxes(*dataDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(cliOut, "stopped %d sandbox(es) left running in %s\n", n, *dataDir)
	return nil
}

package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// cmdNodeSleepAll is sp node sleep-all: it writes the wish to the store of the
// server, as sp node cordon does, and waits until the node has followed it.
func cmdNodeSleepAll(args []string) error {
	fs := flag.NewFlagSet("node sleep-all", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	cancel := fs.Bool("cancel", false, "let the sandboxes wake again, without a reboot")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long to wait until all of them sleep")
	id, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("usage: sp node sleep-all <id> [--timeout 10m] [--cancel] [--data-dir …] [--store …]")
	}
	if *timeout < time.Second || *timeout > gateway.SleepFor {
		return fmt.Errorf("--timeout must be between 1s and %s", gateway.SleepFor)
	}
	st, err := openCLIStore(*dataDir, *dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	name := sanitizeCell(id)
	if err := gateway.SleepAll(ctx, st, id, *cancel); errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("node sleep-all: no node %q in this store (see `sp node ls`)", id)
	} else if err != nil {
		return fmt.Errorf("node %s: %w", name, err)
	}
	if *cancel {
		fmt.Fprintf(cliOut, "the sandboxes of node %s may wake again, within some seconds\n", name)
		return nil
	}

	fmt.Fprintf(cliOut, "asked node %s to put all of its sandboxes to sleep\n", name)
	const every = 500 * time.Millisecond
	left := -1
	for end := time.Now().Add(*timeout); ; {
		n, err := st.GetNode(ctx, id)
		if err != nil {
			return err
		}
		z := gateway.SleepOf(n)
		switch {
		case z == nil:
			return fmt.Errorf("node %s has restarted, or somebody else ended this: its sandboxes may wake", name)
		case z.State == proto.NodeSleepRefused:
			_ = gateway.SleepAll(ctx, st, id, true)
			return fmt.Errorf("node %s: %s", name, sanitizeCell(z.Error))
		case z.State == proto.NodeSleepAsleep:
			fmt.Fprintf(cliOut, "all sandboxes of node %s sleep, and none wakes until it has restarted: reboot its machine now\nor go on without: sp node sleep-all %s --cancel\n", name, name)
			return nil
		case z.State == proto.NodeSleepGoing && z.Left != left:
			left = z.Left
			fmt.Fprintf(cliOut, "%d still to go\n", left)
		}
		if time.Now().After(end) {
			why := "the node didn't answer"
			if z.State == proto.NodeSleepGoing {
				why = fmt.Sprintf("%d sandboxes don't sleep yet (%s), the log of the node says why", z.Left, sanitizeCell(strings.Join(z.Waiting, ", ")))
			}
			return fmt.Errorf("node %s: %s. It goes on; to end it: sp node sleep-all %s --cancel", name, why, name)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("not waiting any more; the node goes on. To end it: sp node sleep-all %s --cancel", name)
		case <-time.After(every):
		}
	}
}

// versionCell is VERSION in sp node ls.
func versionCell(n store.Node) string {
	v := cmp.Or(n.Version, "-")
	if gateway.TooOld(n) {
		v += " (too old)"
	}
	return sanitizeCell(v)
}

// sleepCell is SLEEP-ALL in sp node ls.
func sleepCell(n store.Node) string {
	z := gateway.SleepOf(n)
	switch {
	case z == nil:
		return "-"
	case z.State == proto.NodeSleepGoing:
		return fmt.Sprintf("%d to go", z.Left)
	}
	return z.State
}

package main

import (
	"bufio"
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

// cmdNodeLost gives up a node that is gone. A person says so: from a gateway, a
// node that is gone and one that is cut off look the same.
func cmdNodeLost(args []string) error {
	fs := flag.NewFlagSet("node lost", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long to look for room on other nodes")
	accept := fs.Bool("accept-unreported", false, "also take sandboxes whose last sleep the node could not report, as the bucket has them")
	yes := fs.Bool("yes", false, "do not ask first")
	node, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	if node == "" {
		return errors.New("usage: sp node lost <id> [--accept-unreported] [--timeout 10m] [--yes] [--data-dir …] [--store …]")
	}
	if *timeout < time.Second || *timeout > 24*time.Hour {
		return errors.New("--timeout must be between 1s and 24h")
	}
	st, err := openCLIStore(*dataDir, *dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	n, err := st.GetNode(ctx, node)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("node lost: no node %q in this store (see `sp node ls`)", node)
	} else if err != nil {
		return err
	}
	on, err := gateway.OnNode(ctx, st, node)
	if err != nil {
		return err
	}
	name := sanitizeCell(node)
	if len(on) == 0 {
		fmt.Fprintf(cliOut, "nothing is on node %s\n", name)
		return nil
	}
	taken, stay, lost := gateway.SleepsOf(on)
	fmt.Fprintf(cliErr, "node %s, last heard of %s ago:\n", name, time.Since(n.LastHeartbeat).Round(time.Second))
	fmt.Fprintf(cliErr, "  %d sleep in the bucket: other nodes take them\n", taken)
	fmt.Fprintf(cliErr, "  %d run, or did when it was last heard of: they are lost for good\n", lost)
	if stay > 0 {
		fmt.Fprintf(cliErr, "  %d sleep without a record in the bucket: only this node can wake them\n", stay)
	}
	if !*yes {
		if err := confirmLost(node); err != nil {
			return err
		}
	}
	rs, err := gateway.AskLost(ctx, st, node, proto.LoseNodeRequest{AcceptUnreported: *accept, TimeoutSec: int((*timeout + time.Second - 1) / time.Second)})
	if err != nil {
		return err
	}
	w := newMoveWatch(st, cliOut)
	if len(rs) > 0 {
		if err := w.wait(ctx, rs); err != nil {
			return w.stopped(ctx, err)
		}
	}
	moved, gone := 0, 0
	for _, r := range w.last {
		switch r.State {
		case store.MoveDone:
			moved++
		case store.MoveLost:
			gone++
		}
	}
	fmt.Fprintf(cliOut, "%d sandboxes are on other nodes, %d are lost\n", moved, gone)
	if left := len(w.left()); left > 0 {
		return fmt.Errorf("%d sandboxes stay on node %s", left, name)
	}
	return nil
}

func confirmLost(node string) error {
	if in, ok := cliIn.(*os.File); ok && !isTerminal(in.Fd()) {
		return errors.New("there is no terminal to ask on: --yes goes on without asking")
	}
	fmt.Fprint(cliErr, "Only do this if the node will not come back, or not soon: type its id to go on: ")
	line, err := bufio.NewReader(cliIn).ReadString('\n')
	if strings.TrimSpace(line) != node {
		if err != nil && line == "" {
			fmt.Fprintln(cliErr)
		}
		return errors.New("nothing was done")
	}
	return nil
}

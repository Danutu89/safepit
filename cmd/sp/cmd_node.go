package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func cmdNode(args []string) error {
	const use = "usage: sp node ls | rotate <id> | revoke <id> | cordon <id> | uncordon <id> | drain <id> | move <sandbox> | lost <id> | sleep-all <id> [--data-dir …] [--store …] | stop-sandboxes [--data-dir …]"
	if len(args) == 0 {
		return errors.New(use)
	}
	if isHelp(args[0]) {
		fmt.Fprintln(cliErr, use)
		return nil
	}
	switch args[0] {
	case "ls":
		return cmdNodeList(args[1:])
	case "rotate":
		return cmdNodeRotate(args[1:])
	case "revoke":
		return cmdNodeRevoke(args[1:])
	case "cordon":
		return cmdNodeCordon("cordon", true, args[1:])
	case "uncordon":
		return cmdNodeCordon("uncordon", false, args[1:])
	case "drain":
		return cmdNodeDrain(args[1:])
	case "move":
		return cmdNodeMove(args[1:])
	case "lost":
		return cmdNodeLost(args[1:])
	case "sleep-all":
		return cmdNodeSleepAll(args[1:])
	case "stop-sandboxes":
		return cmdNodeStopSandboxes(args[1:])
	default:
		return fmt.Errorf("unknown node command %q (want ls, rotate, revoke, cordon, uncordon, drain, move, lost, sleep-all or stop-sandboxes)", args[0])
	}
}

func cmdNodeList(args []string) error {
	fs := flag.NewFlagSet("node ls", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	st, err := openCLIStore(*dataDir, *dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	nodes, err := st.ListNodes(context.Background())
	if err != nil {
		return err
	}
	load, err := st.LoadByNode(context.Background())
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(cliOut, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATE\tRUNTIME\tMODE\tURL\tLAST HEARTBEAT\tTOKEN AGE\tPENDING\tROTATE\tCORDONED\tOWNER\tVERSION\tSLEEP-ALL\tSANDBOXES\tFREE MEMORY\tFREE VCPUS\tFREE DISK")
	now := time.Now().UTC()
	for _, n := range nodes {
		mode := "tunnel"
		url := "-"
		if n.URL != "" {
			mode, url = "direct", n.URL
		}
		age := "-"
		if !n.TokenIssuedAt.IsZero() {
			age = now.Sub(n.TokenIssuedAt).Round(time.Second).String()
		}
		pending := "no"
		if n.PendingTokenHash != "" {
			pending = "yes"
		}
		rotate := "no"
		if n.TokenRotate {
			rotate = "yes"
		}
		cordoned := "no"
		if n.Cordoned {
			cordoned = "yes"
		}
		l := load[n.ID]
		sandboxes := strconv.Itoa(l.Sandboxes)
		if n.Capacity > 0 {
			sandboxes += "/" + strconv.Itoa(n.Capacity)
		}
		memory, vcpus, disk := freeOn(n, l)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			sanitizeCell(n.ID), sanitizeCell(n.State), sanitizeCell(n.Runtime), mode, sanitizeCell(url), n.LastHeartbeat.UTC().Format(time.RFC3339), age, pending, rotate, cordoned, sanitizeCell(cmp.Or(n.OwnerID, "-")),
			versionCell(n), sleepCell(n), sandboxes, memory, vcpus, disk)
	}
	return tw.Flush()
}

// freeOn is what n has left for new sandboxes, "-" where it doesn't say what it
// has, and "any" for what it doesn't count.
func freeOn(n store.Node, l store.NodeLoad) (memory, vcpus, disk string) {
	res, says := n.Has()
	if !says {
		return "-", "-", "-"
	}
	free := proto.FreeOn(res, l.Taken)
	gib := func(mib *int64, none string) string {
		if mib == nil {
			return none
		}
		return strconv.FormatFloat(float64(*mib)/1024, 'f', 1, 64) + " GiB"
	}
	vcpus = "any"
	if free.VCPUs != nil {
		vcpus = strconv.FormatInt(*free.VCPUs, 10)
	}
	return gib(free.MemoryMiB, "any"), vcpus, gib(free.DiskMiB, "-")
}

func parseNodeIDFlags(name string, args []string) (id, dataDir, dsn string, err error) {
	fs := flag.NewFlagSet("node "+name, flag.ExitOnError)
	dd := fs.String("data-dir", defaultDataDir(), "state directory")
	s := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	if id, err = parseOneArg(fs, args); err != nil {
		return "", "", "", err
	}
	if id == "" {
		return "", "", "", fmt.Errorf("usage: sp node %s <id> [--data-dir …] [--store …]", name)
	}
	return id, *dd, *s, nil
}

func cmdNodeRotate(args []string) error {
	id, dataDir, dsn, err := parseNodeIDFlags("rotate", args)
	if err != nil {
		return err
	}
	st, err := openCLIStore(dataDir, dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if ns, ok := st.(store.NodeTokenStore); ok {
		if err := ns.RequestNodeTokenRotation(ctx, id); err != nil {
			return err
		}
	} else {
		n, err := st.GetNode(ctx, id)
		if err != nil {
			return err
		}
		n.TokenRotate = true
		if err := st.UpsertNode(ctx, n); err != nil {
			return err
		}
	}
	fmt.Fprintf(cliOut, "rotation requested for node %s (at its next heartbeat)\n", id)
	return nil
}

func cmdNodeCordon(name string, cordoned bool, args []string) error {
	id, dataDir, dsn, err := parseNodeIDFlags(name, args)
	if err != nil {
		return err
	}
	st, err := openCLIStore(dataDir, dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.SetNodeCordoned(context.Background(), id, cordoned); errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("node %s: no node %q in this store (see `sp node ls`)", name, id)
	} else if err != nil {
		return err
	}
	if cordoned {
		fmt.Fprintf(cliOut, "node %s gets no new sandboxes; those it has go on\n", id)
	} else {
		fmt.Fprintf(cliOut, "node %s gets new sandboxes again\n", id)
	}
	return nil
}

func cmdNodeRevoke(args []string) error {
	id, dataDir, dsn, err := parseNodeIDFlags("revoke", args)
	if err != nil {
		return err
	}
	st, err := openCLIStore(dataDir, dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	if ns, ok := st.(store.NodeTokenStore); ok {
		if err := ns.RevokeNodeToken(ctx, id, now); err != nil {
			return err
		}
	} else {
		n, err := st.GetNode(ctx, id)
		if err != nil {
			return err
		}
		n.TokenHash = ""
		n.TokenEnc = ""
		n.PendingTokenHash = ""
		n.PendingTokenEnc = ""
		n.PendingTokenIssuedAt = time.Time{}
		n.TokenRotate = false
		n.State = "revoked"
		n.LastHeartbeat = time.Unix(1, 0).UTC()
		if err := st.UpsertNode(ctx, n); err != nil {
			return err
		}
	}
	fmt.Fprintf(cliOut, "revoked node token for %s\n", id)
	return nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// cmdNodeLabel is sp node label. It leaves the labels that it doesn't name.
func cmdNodeLabel(args []string) error {
	const use = "usage: sp node label <id> NAME=VALUE… [--data-dir …] [--store …]"
	fs := cliFlagSet("node label")
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, use)
		fmt.Fprintf(cliErr, "The names are %s. NAME= takes one away.\n", strings.Join(proto.LabelNames, ", "))
		cliPrintDefaults(fs)
	}
	pos, done, err := parseMixed(fs, args)
	if done || err != nil {
		return err
	}
	if len(pos) < 2 || strings.Contains(pos[0], "=") {
		return errors.New(use)
	}
	id := pos[0]
	set, away := proto.NodeLabels{}, []string{}
	for _, arg := range pos[1:] {
		name, value, ok := strings.Cut(arg, "=")
		if ok && value == "" && slices.Contains(proto.LabelNames, name) {
			away = append(away, name)
		} else if err := set.Set(arg); err != nil {
			return fmt.Errorf("node label: %w", err)
		}
	}
	for _, name := range away {
		if set[name] != "" {
			return fmt.Errorf("node label: the label %s is there twice", name)
		}
	}
	st, err := openCLIStore(*dataDir, *dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	n, err := st.GetNode(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("node label: no node %q in this store (see `sp node ls`)", id)
	} else if err != nil {
		return err
	}
	labels := proto.NodeLabels{}
	maps.Copy(labels, n.Labels)
	maps.Copy(labels, set)
	for _, name := range away {
		delete(labels, name)
	}
	if err := gateway.SetNodeLabels(ctx, st, id, labels); err != nil {
		return fmt.Errorf("node label: %w", err)
	}
	if len(labels) == 0 {
		fmt.Fprintf(cliOut, "node %s has no labels\n", sanitizeCell(id))
		return nil
	}
	fmt.Fprintf(cliOut, "node %s: %s\n", sanitizeCell(id), labels)
	return nil
}

func nodeIDsWith(ctx context.Context, st store.Store, l proto.NodeLabels) (ids []string, err error) {
	nodes, err := gateway.NodesWith(ctx, st, l)
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	return ids, err
}

// warnLoneNodes says which nodes have nobody to stand in for them. A sandbox with a
// memory runs only on the runtime and the processor that it began on, so what is on
// such a node can't be drained, or wake elsewhere, whatever else there is.
func warnLoneNodes(nodes []store.Node, now time.Time) {
	var there []store.Node // of the installation
	for _, n := range nodes {
		if n.OwnerID == "" && n.State != "revoked" && now.Sub(n.LastHeartbeat) <= gateway.NodeTTL {
			there = append(there, n)
		}
	}
	if len(there) < 2 {
		return // nobody expects another one
	}
	for _, n := range there {
		if slices.ContainsFunc(there, func(o store.Node) bool {
			return o.ID != n.ID && o.Runtime == n.Runtime && o.CPUTemplate == n.CPUTemplate && o.State == "ready" && !o.Cordoned
		}) {
			continue
		}
		kind := "runtime " + n.Runtime
		if n.CPUTemplate != "" {
			kind += " and the CPU template " + n.CPUTemplate
		}
		fmt.Fprintf(cliErr, "warning: no other node that takes sandboxes has the %s of %s: its sandboxes can't move or wake elsewhere, and their forks only fit there\n", sanitizeCell(kind), sanitizeCell(n.ID))
	}
}

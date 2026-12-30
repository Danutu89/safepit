package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func cmdHostService(args []string) error {
	const use = "usage: sp host-service ls | set <name> --socket PATH --owners OWNERS | rm <name> [--data-dir …] [--store …]"
	if len(args) == 0 {
		return errors.New(use)
	}
	if isHelp(args[0]) {
		fmt.Fprintln(cliErr, use)
		return nil
	}
	switch args[0] {
	case "ls":
		return cmdHostServiceList(args[1:])
	case "set":
		return cmdHostServiceSet(args[1:])
	case "rm":
		return cmdHostServiceRemove(args[1:])
	default:
		return fmt.Errorf("unknown host-service command %q (want ls, set or rm)", args[0])
	}
}

func hostServiceStore(what string) (fs *flag.FlagSet, open func() (store.Store, error)) {
	fs = flag.NewFlagSet("host-service "+what, flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory (default $SAFEPIT_DATA_DIR or ~/.safepit)")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	return fs, func() (store.Store, error) { return openKeyStore(*dataDir, *dsn, what != "ls") }
}

func cmdHostServiceList(args []string) error {
	fs, open := hostServiceStore("ls")
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Close()
	list, _, err := st.ListHostServices(context.Background())
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(cliOut, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSOCKET\tCONNECTIONS\tPER OWNER\tOWNERS")
	for _, h := range list {
		owners := strings.Join(h.Owners, ",")
		if owners == "" {
			owners = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\n", sanitizeCell(h.Name), sanitizeCell(h.Socket), h.MaxConnections, h.MaxConnectionsPerOwner, sanitizeCell(owners))
	}
	return tw.Flush()
}

func cmdHostServiceSet(args []string) error {
	fs, open := hostServiceStore("set")
	socket := fs.String("socket", "", "absolute path of the Unix socket on the servers; the node connects as the user nobody")
	var owners cliKVFlag
	fs.Var(&owners, "owners", "who may use it: owner ids, comma-separated, repeatable; '*' = every owner, none = nobody")
	conns := fs.Int("max-connections", proto.DefaultServiceConns, "open connections at once on each server, of all sandboxes together; 0 = no limit")
	perOwner := fs.Int("max-connections-per-owner", proto.DefaultServiceOwnerConns, "the same for the sandboxes of one owner; 0 = no limit")
	name, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	if name == "" || *socket == "" || len(owners) == 0 {
		return errors.New("usage: sp host-service set <name> --socket PATH --owners OWNERS [--max-connections N] [--max-connections-per-owner N] [--data-dir …] [--store …]")
	}
	ids, err := listFlag("--owners", owners)
	if err != nil {
		return err
	}
	if len(ids) == 1 && ids[0] == "none" {
		ids = []string{}
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Close()
	h, _, err := gateway.PutHostService(context.Background(), st, name, proto.PutHostServiceRequest{Socket: *socket, Owners: ids, MaxConnections: conns, MaxConnectionsPerOwner: perOwner})
	if err != nil {
		return fmt.Errorf("host-service set: %w", err)
	}
	fmt.Fprintf(cliOut, "%s is %s; the nodes know it with their next heartbeat, within about 10 seconds\n", h.Name, h.Socket)
	return nil
}

func cmdHostServiceRemove(args []string) error {
	fs, open := hostServiceStore("rm")
	name, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	if name == "" {
		return errors.New("usage: sp host-service rm <name> [--data-dir …] [--store …]")
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Close()
	err = st.DeleteHostService(context.Background(), name)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("no host service %q in this store (see `sp host-service ls`)", name)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(cliOut, "removed %s; the nodes close its connections with their next heartbeat, within about 10 seconds\n", name)
	return nil
}

// parseService reads a --service: NAME=PATH or NAME=PATH:TCP_PORT.
func parseService(s string) (proto.SandboxService, error) {
	name, path, ok := strings.Cut(s, "=")
	sv := proto.SandboxService{Name: name, Path: path}
	if i := strings.LastIndexByte(path, ':'); i >= 0 {
		port, err := strconv.Atoi(path[i+1:])
		if err != nil || port < 1 {
			return sv, errors.New("want a port after ':'")
		}
		sv.Path, sv.TCPPort = path[:i], port
	}
	if !ok {
		return sv, errors.New("want NAME=PATH or NAME=PATH:PORT, such as mysql=/run/mysql.sock:3306")
	}
	return sv, proto.CheckServices([]proto.SandboxService{sv})
}

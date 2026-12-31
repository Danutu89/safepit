package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func cmdKey(args []string) error {
	const use = "usage: sp key create [--owner O] [--name N] [limits] | ls | set <id> [limits] | revoke <id> [--data-dir …] [--store …]"
	if len(args) == 0 {
		return errors.New(use)
	}
	if isHelp(args[0]) {
		fmt.Fprintln(cliErr, use)
		return nil
	}
	switch args[0] {
	case "create":
		return cmdKeyCreate(args[1:])
	case "ls":
		return cmdKeyList(args[1:])
	case "set":
		return cmdKeySet(args[1:])
	case "revoke":
		return cmdKeyRevoke(args[1:])
	default:
		return fmt.Errorf("unknown key command %q (want create, ls, set or revoke)", args[0])
	}
}

// openKeyStore opens the store like the other local admin commands, and says
// when a running server won't notice.
func openKeyStore(dataDir, dsn string, write bool) (store.Store, error) {
	if dsn == "memory" {
		return nil, errors.New("--store=memory: that store only exists inside the server, which prints its key at every start")
	}
	if write && (dsn == "file" || strings.HasPrefix(dsn, "file:")) {
		fmt.Fprintln(cliErr, "warning: the file store is read only when the server starts: stop the server before this command and start it after")
	}
	return openCLIStore(dataDir, dsn)
}

func cmdKeyCreate(args []string) error {
	fs := flag.NewFlagSet("key create", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory (default $SAFEPIT_DATA_DIR or ~/.safepit)")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	owner := fs.String("owner", "dev", "who the key acts as: keys of one owner share sandboxes and quota")
	name := fs.String("name", "", "label shown by `sp key ls`")
	var limits keyPolicyFlags
	limits.register(fs)
	parseFlags(fs, args)
	if fs.NArg() > 0 {
		return fmt.Errorf("key create: unexpected argument %q (the owner goes in --owner)", fs.Arg(0))
	}
	if *owner == "" {
		return errors.New("key create: --owner must not be empty")
	}
	var policy *proto.KeyPolicy
	if len(limits.set()) > 0 {
		policy = &proto.KeyPolicy{}
		if err := limits.apply(policy); err != nil {
			return fmt.Errorf("key create: %w", err)
		}
	}
	stored, err := gateway.EncodeKeyPolicy(policy)
	if err != nil {
		return fmt.Errorf("key create: %w", err)
	}
	st, err := openKeyStore(*dataDir, *dsn, true)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if err := checkStateImported(ctx, st, "key create", *dataDir, *dsn); err != nil {
		return err
	}
	if err := checkSecretNames(ctx, st, *owner, limits.secrets()); err != nil {
		return fmt.Errorf("key create: --secret: %w", err)
	}
	region, err := gateway.StoredRegion(ctx, st)
	if err != nil {
		return err
	}
	key, shown := gateway.NewAPIKey(region)
	k := store.APIKey{
		ID: randomHexCLI("key_", 8), OwnerID: *owner, Name: *name,
		Hash: store.HashKey(key), Prefix: shown, CreatedAt: time.Now().UTC(), Policy: stored,
	}
	if err := st.CreateAPIKey(ctx, k); err != nil {
		return err
	}
	fmt.Fprintf(cliOut, "key: %s\nid: %s\nowner: %s\nname: %s\n", key, k.ID, k.OwnerID, k.Name)
	if policy != nil {
		fmt.Fprintf(cliOut, "policy: %s\n", policyText(policy))
	}
	return nil
}

// checkStateImported refuses, for the command what, a first key or secret in a
// SQLite store while a state.json waits next to it: the server imports that file
// only into an empty store.
func checkStateImported(ctx context.Context, st store.Store, what, dataDir, dsn string) error {
	if dsn != "" && dsn != "sqlite" && !strings.HasPrefix(dsn, "sqlite:") {
		return nil
	}
	legacy := filepath.Join(dataDir, "state.json")
	if _, err := os.Stat(legacy); err != nil {
		return nil
	}
	keys, err := st.ListAPIKeys(ctx)
	if err != nil || len(keys) > 0 {
		return err
	}
	return fmt.Errorf("%s: %s is not imported yet: start the server once first (or use --store=file, if the server does)", what, legacy)
}

func cmdKeyList(args []string) error {
	fs := flag.NewFlagSet("key ls", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	st, err := openKeyStore(*dataDir, *dsn, false)
	if err != nil {
		return err
	}
	defer st.Close()
	list, err := st.ListAPIKeys(context.Background())
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(cliOut, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tOWNER\tNAME\tKEY\tLAST USED\tCREATED\tREVOKED\tSANDBOX\tPOLICY")
	for _, k := range list {
		name, rev, sandbox := k.Name, "-", "-"
		if name == "" {
			name = "-"
		}
		if k.RevokedAt != nil {
			rev = k.RevokedAt.UTC().Format(time.RFC3339)
		}
		if k.SandboxID != "" {
			sandbox = k.SandboxID
		}
		used := "-"
		if k.LastUsedAt != nil {
			used = k.LastUsedAt.UTC().Format(time.RFC3339)
			if c := gateway.StoredClient(k); c != nil {
				used += " " + clientName(c)
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s…\t%s\t%s\t%s\t%s\t%s\n", sanitizeCell(k.ID), sanitizeCell(k.OwnerID), sanitizeCell(name), sanitizeCell(k.Prefix), sanitizeCell(used), k.CreatedAt.UTC().Format(time.RFC3339), rev, sanitizeCell(sandbox), storedPolicyText(k.Policy))
	}
	return tw.Flush()
}

func cmdKeyRevoke(args []string) error {
	fs := flag.NewFlagSet("key revoke", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	id, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("usage: sp key revoke <id> [--data-dir …] [--store …]")
	}
	st, err := openKeyStore(*dataDir, *dsn, true)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.RevokeAPIKey(ctx, id, time.Now().UTC()); errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("key revoke: no API key %q in this store (see `sp key ls`)", id)
	} else if err != nil {
		return err
	}
	fmt.Fprintf(cliOut, "revoked API key %s\n", id)
	keys, err := st.ListAPIKeys(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(keys, func(k store.APIKey) bool { return k.RevokedAt == nil && k.SandboxID == "" }) {
		fmt.Fprintf(cliErr, "warning: no active API key is left, and starting the server again does not create one; make one with: %s\n", keyCreateCommand(*dataDir, *dsn))
	}
	return nil
}

// keyCreateCommand is the command that makes a key for a server with this
// data dir and store. A Postgres DSN may hold a password: the command reads it
// from SAFEPIT_DATABASE_URL instead.
func keyCreateCommand(dataDir, dsn string) string {
	cmd := "sp key create --data-dir=" + shellQuote(dataDir)
	switch {
	case dsn == "" || dsn == "sqlite" || dsn == "sqlite:"+filepath.Join(dataDir, "safepit.db"):
	case strings.HasPrefix(dsn, "postgres"):
		cmd += " --store=postgres"
	default:
		cmd += " --store=" + shellQuote(dsn)
	}
	return cmd
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)

func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/store"
)

// cmdSecret manages the named secrets, which only who runs the server can: no
// request to it writes or lists them.
func cmdSecret(args []string) error {
	const use = "usage: sp secret set <name> --provider NAME | --bind HOST=HEADER[:FORMAT] … | ls | rm <name> [--owner O] [--data-dir …] [--store …]"
	if len(args) == 0 {
		return errors.New(use)
	}
	if isHelp(args[0]) {
		fmt.Fprintln(cliErr, use)
		return nil
	}
	switch args[0] {
	case "set":
		return cmdSecretSet(args[1:])
	case "ls":
		return cmdSecretList(args[1:])
	case "rm":
		return cmdSecretRemove(args[1:])
	default:
		return fmt.Errorf("unknown secret command %q (want set, ls or rm)", args[0])
	}
}

func cmdSecretSet(args []string) error {
	fs := flag.NewFlagSet("secret set", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory of the server, with its cluster secret")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	owner := fs.String("owner", "dev", "whose API keys may use it")
	var flags secretFlags
	flags.register(fs)
	name, err := parseOneArg(fs, args)
	if err != nil {
		// Not repeated: it may be the value.
		return errors.New("secret set: unexpected argument: give only the name and, before or after it, all the flags; the value is read from stdin")
	}
	if name == "" {
		return errors.New("usage: sp secret set <name> --provider NAME | --bind HOST=HEADER[:FORMAT] [--env NAME] [--placeholder TEXT] [--owner O] [--data-dir …] [--store …] (the value is read from stdin)")
	}
	if *owner == "" {
		return errors.New("secret set: --owner must not be empty")
	}
	clusterSecret, err := app.ReadClusterSecret(*dataDir)
	if err != nil {
		return fmt.Errorf("secret set: %w", err)
	}
	st, err := openKeyStore(*dataDir, *dsn, true)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if err := checkStateImported(ctx, st, "secret set", *dataDir, *dsn); err != nil {
		return err
	}
	all, err := st.ListSecrets(ctx, "")
	if err != nil {
		return err
	}
	var old *gateway.SecretConfig
	unreadable, oldUnreadable := 0, false
	for _, o := range all {
		readable := gateway.CanReadSecret(clusterSecret, o)
		if o.OwnerID != *owner || o.Name != name {
			if !readable {
				unreadable++
			}
			continue
		}
		// What the row says is not taken for granted: a new value would go there.
		if oldUnreadable = !readable; readable {
			c, err := gateway.ConfigOf(o)
			if err != nil {
				return fmt.Errorf("secret set: %w", err)
			}
			old = &c
		}
	}
	cfg, err := flags.config(old)
	if err != nil {
		if oldUnreadable {
			return fmt.Errorf("secret set: %s can't be read with this cluster secret, so say again where it goes: %w", name, err)
		}
		return fmt.Errorf("secret set: %w", err)
	}
	value, err := readSecretValue()
	if err != nil {
		return fmt.Errorf("secret set: %w", err)
	}
	sec, err := gateway.SealSecret(clusterSecret, *owner, name, cfg, value)
	if err != nil {
		return err
	}
	if err := st.PutSecret(ctx, sec); err != nil {
		return err
	}
	places := make([]string, len(cfg.Bindings))
	for i, b := range cfg.Bindings {
		places[i] = b.Header + " for " + b.Domain
	}
	fmt.Fprintf(cliOut, "stored secret %s of owner %s: %s\n", sec.Name, sanitizeCell(sec.OwnerID), strings.Join(places, ", "))
	if unreadable > 0 {
		fmt.Fprintf(cliErr, "warning: %d other secrets of this store can't be read with this cluster secret; if the server has another one (SAFEPIT_CLUSTER_SECRET), it can't read %s either\n", unreadable, sec.Name)
	}
	return nil
}

// maxSecretBytes bounds a value: servers refuse headers far smaller than this.
const maxSecretBytes = 64 << 10

// readSecretValue reads a value from a prompt that doesn't show it, or
// from stdin, all of it but the line break at the end: a value of more lines is
// refused later, not cut to its first.
func readSecretValue() (string, error) {
	if f, ok := cliIn.(*os.File); ok && isTerminal(f.Fd()) {
		return readPasswordNoEcho(f, cliErr, "Value: ")
	}
	b, err := io.ReadAll(io.LimitReader(cliIn, maxSecretBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxSecretBytes {
		return "", errors.New("the value is larger than 64 KiB")
	}
	return strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r"), nil
}

func cmdSecretList(args []string) error {
	fs := flag.NewFlagSet("secret ls", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	owner := fs.String("owner", "", "only the secrets of this owner")
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	st, err := openKeyStore(*dataDir, *dsn, false)
	if err != nil {
		return err
	}
	defer st.Close()
	list, err := st.ListSecrets(context.Background(), *owner)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(cliOut, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tOWNER\tDOMAIN\tHEADER\tFORMAT\tENV\tCREATED\tUPDATED")
	for _, sec := range list {
		cfg, err := gateway.ConfigOf(sec)
		if err != nil {
			cfg.Bindings = []gateway.Binding{{Domain: "unreadable", Header: "-", Format: "-"}}
		}
		for _, b := range cfg.Bindings { // a line for each place it goes to
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", sanitizeCell(sec.Name), sanitizeCell(sec.OwnerID), sanitizeCell(b.Domain), sanitizeCell(b.Header),
				sanitizeCell(b.Format), cmp.Or(sanitizeCell(strings.Join(cfg.Env, ",")), "-"), sec.CreatedAt.UTC().Format(time.RFC3339), sec.UpdatedAt.UTC().Format(time.RFC3339))
		}
	}
	return tw.Flush()
}

func cmdSecretRemove(args []string) error {
	fs := flag.NewFlagSet("secret rm", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	owner := fs.String("owner", "dev", "whose secret it is")
	force := fs.Bool("force", false, "also when API keys or sandboxes use it: the keys can't make sandboxes and the sandboxes can't reach where it goes, until that is changed or the secret is stored again")
	name, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	if name == "" {
		return errors.New("usage: sp secret rm <name> [--owner O] [--force] [--data-dir …] [--store …]")
	}
	st, err := openKeyStore(*dataDir, *dsn, true)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if err := checkSecretNames(ctx, st, *owner, []string{name}); err != nil {
		return fmt.Errorf("secret rm: %w", err)
	}
	if !*force {
		keys, err := st.ListAPIKeys(ctx)
		if err != nil {
			return err
		}
		var users []string
		for _, k := range keys {
			if k.OwnerID != *owner || k.RevokedAt != nil || k.SandboxID != "" {
				continue
			}
			if p, err := gateway.ParseKeyPolicy(k.Policy); err == nil && p != nil && slices.Contains(p.Secrets, name) {
				users = append(users, sanitizeCell(k.ID))
			}
		}
		if len(users) > 0 {
			return fmt.Errorf("secret rm: %s is used by %s, which could make no sandbox without it: change their --secret with `sp key set` first, or use --force", name, strings.Join(users, ", "))
		}
		ro, err := st.SecretRollout(ctx, *owner, name, 5)
		if err != nil {
			return err
		}
		if ro.Sandboxes > 0 {
			return fmt.Errorf("secret rm: %s is used by %d sandboxes, whose requests to where it goes would be refused; delete them first, or use --force", name, ro.Sandboxes)
		}
	}
	if err := st.DeleteSecret(ctx, *owner, name); err != nil {
		return err
	}
	fmt.Fprintf(cliOut, "removed secret %s of owner %s\n", name, sanitizeCell(*owner))
	return nil
}

// checkSecretNames refuses names that owner has no secret for: a key given one
// could make no sandbox.
func checkSecretNames(ctx context.Context, st store.Store, owner string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	all, err := st.ListSecrets(ctx, owner)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !slices.ContainsFunc(all, func(sec store.Secret) bool { return sec.OwnerID == owner && sec.Name == name }) {
			return fmt.Errorf("owner %q has no secret %q (see `sp secret ls`)", owner, name)
		}
	}
	return nil
}

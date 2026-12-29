package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/store"
)

// adminOverlap is how long the token before a rotation still works.
const adminOverlap = 24 * time.Hour

func cmdAdmin(args []string) error {
	const use = "usage: sp admin create [--name N] | ls | rotate <id> | revoke <id> [--data-dir …] [--store …]"
	if len(args) == 0 {
		return errors.New(use)
	}
	if isHelp(args[0]) {
		fmt.Fprintln(cliErr, use)
		return nil
	}
	switch args[0] {
	case "create":
		return cmdAdminCreate(args[1:])
	case "ls":
		return cmdAdminList(args[1:])
	case "rotate", "revoke":
		return cmdAdminChange(args[0], args[1:])
	default:
		return fmt.Errorf("unknown admin command %q (want create, ls, rotate or revoke)", args[0])
	}
}

func cmdAdminCreate(args []string) error {
	fs := flag.NewFlagSet("admin create", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory (default $SAFEPIT_DATA_DIR or ~/.safepit)")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	name := fs.String("name", "", "what the token is for")
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	if len(*name) > 200 || strings.ContainsFunc(*name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return errors.New("admin create: --name must be at most 200 bytes on one line")
	}
	st, err := openKeyStore(*dataDir, *dsn, true)
	if err != nil {
		return err
	}
	defer st.Close()
	token, prefix := gateway.NewAdminToken()
	t := store.AdminToken{ID: gateway.NewAdminID(), Name: *name, Hash: store.HashKey(token), Prefix: prefix, CreatedAt: time.Now().UTC()}
	if err := st.CreateAdminToken(context.Background(), t); err != nil {
		return err
	}
	fmt.Fprintf(cliOut, "token: %s\nid: %s\nname: %s\n", token, t.ID, t.Name)
	fmt.Fprintln(cliErr, "It can do everything, for every owner, on the address of --admin-listen. It is not shown again.")
	return nil
}

func cmdAdminList(args []string) error {
	fs := flag.NewFlagSet("admin ls", flag.ExitOnError)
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
	list, err := st.ListAdminTokens(context.Background())
	if err != nil {
		return err
	}
	at := func(t *time.Time) string {
		if t == nil {
			return "-"
		}
		return t.UTC().Format(time.RFC3339)
	}
	tw := tabwriter.NewWriter(cliOut, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tTOKEN\tCREATED\tLAST USED\tREVOKED")
	for _, t := range list {
		fmt.Fprintf(tw, "%s\t%s\t%s…\t%s\t%s\t%s\n", sanitizeCell(t.ID), sanitizeCell(cmp.Or(t.Name, "-")), sanitizeCell(t.Prefix), at(&t.CreatedAt), at(t.LastUsedAt), at(t.RevokedAt))
	}
	return tw.Flush()
}

// cmdAdminChange is sp admin rotate and sp admin revoke.
func cmdAdminChange(what string, args []string) error {
	fs := flag.NewFlagSet("admin "+what, flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	id, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("usage: sp admin %s <id> [--data-dir …] [--store …]", what)
	}
	st, err := openKeyStore(*dataDir, *dsn, true)
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now().UTC()
	token, prefix := gateway.NewAdminToken()
	if what == "rotate" {
		err = st.RotateAdminToken(context.Background(), id, store.HashKey(token), prefix, now.Add(adminOverlap))
	} else {
		err = st.RevokeAdminToken(context.Background(), id, now)
	}
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("admin %s: no admin token %q that works in this store (see `sp admin ls`)", what, id)
	}
	if err != nil {
		return err
	}
	if what == "rotate" {
		fmt.Fprintf(cliOut, "token: %s\nid: %s\nold token works until: %s\n", token, id, now.Add(adminOverlap).Format(time.RFC3339))
	} else {
		fmt.Fprintf(cliOut, "revoked admin token %s\n", id)
	}
	return nil
}

package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/store"
)

// openCLIStore opens the store of a local admin command (sp token / sp node)
// directly, without a running gateway: same --data-dir/--store resolution as
// `sp server`. A Postgres database may belong to several servers of an older
// version: only `sp migrate` and those servers change its schema.
func openCLIStore(dataDir, dsn string) (store.Store, error) {
	dsn, err := cliDSN(dataDir, dsn)
	if err != nil {
		return nil, err
	}
	return store.OpenWith(context.Background(), dsn, store.MigrateOptions{OnlyNew: strings.HasPrefix(dsn, "postgres")})
}

// cliDSN is the full DSN of what --data-dir and --store name.
func cliDSN(dataDir, dsn string) (string, error) {
	if dsn == "" {
		dsn = "sqlite:" + filepath.Join(dataDir, "safepit.db")
	}
	switch dsn {
	case "memory":
		return "", errors.New("--store=memory: that store only exists inside the server")
	case "sqlite":
		dsn = "sqlite:" + filepath.Join(dataDir, "safepit.db")
	case "file":
		dsn = "file:" + filepath.Join(dataDir, "state.json")
	case "postgres":
		env := os.Getenv("SAFEPIT_DATABASE_URL")
		if env == "" {
			return "", errors.New("store postgres: set --store=postgres://… or SAFEPIT_DATABASE_URL")
		}
		dsn = env
	}
	return dsn, nil
}

func randomHexCLI(prefix string, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + hex.EncodeToString(b)
}

func cmdToken(args []string) error {
	const use = "usage: sp token create [--ttl 24h] [--max-uses N] [--owner O] | ls | revoke <id> [--data-dir …] [--store …]"
	if len(args) == 0 {
		return errors.New(use)
	}
	if isHelp(args[0]) {
		fmt.Fprintln(cliErr, use)
		return nil
	}
	switch args[0] {
	case "create":
		return cmdTokenCreate(args[1:])
	case "ls":
		return cmdTokenList(args[1:])
	case "revoke":
		return cmdTokenRevoke(args[1:])
	default:
		return fmt.Errorf("unknown token command %q (want create, ls or revoke)", args[0])
	}
}

func cmdTokenCreate(args []string) error {
	fs := flag.NewFlagSet("token create", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory (default $SAFEPIT_DATA_DIR or ~/.safepit)")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	ttl := fs.Duration("ttl", 24*time.Hour, "token lifetime (0 = never expires)")
	maxUses := fs.Int("max-uses", 0, "max registrations with this token (0 = unlimited)")
	owner := fs.String("owner", "", "the nodes that join with it are for sandboxes of this owner only")
	parseFlags(fs, args)
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	if *ttl < 0 {
		return errors.New("token create: --ttl must be >= 0")
	}
	if *maxUses < 0 {
		return errors.New("token create: --max-uses must be >= 0")
	}
	st, err := openCLIStore(*dataDir, *dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	js, ok := st.(store.JoinTokenStore)
	if !ok {
		return errors.New("token create: store does not support join tokens")
	}
	prefix := gateway.JoinTokenPrefix
	if *owner != "" {
		if err := gateway.CheckNewOwner(context.Background(), st, *owner); err != nil {
			return err
		}
		prefix = store.OwnJoinTokenPrefix
	}
	region, err := gateway.StoredRegion(context.Background(), st)
	if err != nil {
		return err
	}
	token := gateway.NewToken(prefix, region)
	id := randomHexCLI("jt_", 8)
	now := time.Now().UTC()
	var expires *time.Time
	if *ttl > 0 {
		t := now.Add(*ttl)
		expires = &t
	}
	if err := js.CreateJoinToken(context.Background(), store.JoinToken{
		ID: id, OwnerID: *owner, TokenHash: store.HashJoinToken(token), CreatedAt: now, ExpiresAt: expires, MaxUses: *maxUses,
	}); err != nil {
		return err
	}
	exp := "never"
	if expires != nil {
		exp = expires.Format(time.RFC3339)
	}
	uses := "unlimited"
	if *maxUses > 0 {
		uses = fmt.Sprintf("%d", *maxUses)
	}
	fmt.Fprintf(cliOut, "token: %s\nid: %s\nexpires: %s\nmax_uses: %s\n", token, id, exp, uses)
	return nil
}

func cmdTokenList(args []string) error {
	fs := flag.NewFlagSet("token ls", flag.ExitOnError)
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
	js, ok := st.(store.JoinTokenStore)
	if !ok {
		return errors.New("token ls: store does not support join tokens")
	}
	list, err := js.ListJoinTokens(context.Background())
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(cliOut, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tCREATED\tEXPIRES\tUSES\tMAX\tREVOKED\tOWNER")
	for _, t := range list {
		exp := "never"
		if t.ExpiresAt != nil {
			exp = t.ExpiresAt.UTC().Format(time.RFC3339)
		}
		max := "unlimited"
		if t.MaxUses > 0 {
			max = fmt.Sprintf("%d", t.MaxUses)
		}
		rev := "-"
		if t.RevokedAt != nil {
			rev = t.RevokedAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n", t.ID, t.CreatedAt.UTC().Format(time.RFC3339), exp, t.Uses, max, rev, sanitizeCell(cmp.Or(t.OwnerID, "-")))
	}
	return tw.Flush()
}

func cmdTokenRevoke(args []string) error {
	fs := flag.NewFlagSet("token revoke", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	id, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("usage: sp token revoke <id> [--data-dir …] [--store …]")
	}
	st, err := openCLIStore(*dataDir, *dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	js, ok := st.(store.JoinTokenStore)
	if !ok {
		return errors.New("token revoke: store does not support join tokens")
	}
	if err := js.RevokeJoinToken(context.Background(), id, time.Now().UTC()); err != nil {
		return err
	}
	fmt.Fprintf(cliOut, "revoked join token %s\n", id)
	return nil
}

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/templates"
)

// `sp template add` gives the server a template of its operator: the files, as
// sp template pull --from installs them, and the row that the gateway looks up
// for every create. `sp template rm` takes both away.

const (
	addUsage = "usage: sp template add <name> --from FILE|URL --sha256 SUM [--vcpus N] [--memory SIZE] [--disk SIZE] [--description TEXT] [--runtime R] [--replace] [--data-dir DIR] [--store DSN]"
	rmUsage  = "usage: sp template rm <name> [--data-dir DIR] [--store DSN | --files-only]"
)

func cmdTemplateAdd(args []string) error {
	fs := cliFlagSet("template add")
	dataDir := fs.String("data-dir", defaultDataDir(), "the data directory of the server")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	rt := fs.String("runtime", "auto", "what the server runs sandboxes with: auto | firecracker | gvisor")
	replace := fs.Bool("replace", false, "also replace files that are there under this name already")
	from := fs.String("from", "", "the .tar or .tar.gz `file` or https URL with the files; without it they are not installed here")
	sum := fs.String("sha256", "", "the checksum that the file of --from must have")
	var req proto.CreateTemplateRequest
	fs.Func("vcpus", "virtual CPUs of a sandbox that asks for none (default 1)", func(s string) (err error) {
		if req.VCPUs, err = strconv.Atoi(s); err != nil || req.VCPUs < 1 {
			return errors.New("want a number, at least 1")
		}
		return nil
	})
	fs.Func("memory", "its memory, in MiB or like 2G (default 512)", func(s string) (err error) {
		req.MemoryMiB, err = parseMiB(s)
		return err
	})
	fs.Func("disk", "its disk, in MiB or like 10G (default 4096)", func(s string) (err error) {
		req.DiskMiB, err = parseMiB(s)
		return err
	})
	fs.StringVar(&req.Description, "description", "", "one line about it, which every API key can read")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, addUsage)
		fmt.Fprintln(cliErr, "Adds a template of your own to this server, as root, without a restart. With several")
		fmt.Fprintln(cliErr, "nodes, run sp template pull <name> --from … --sha256 … on each of the others.")
		cliPrintDefaults(fs)
	}
	name, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if name == "" {
		return errors.New(addUsage)
	}
	req.ID = name
	if *sum, err = checkFrom(*from, *sum); err != nil {
		return fmt.Errorf("template add: %w", err)
	}
	st, err := templateStore("template add", *dataDir, *dsn)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx, stop := pullContext()
	defer stop()
	there, err := gateway.CheckNewTemplate(ctx, st, req)
	if err != nil {
		return fmt.Errorf("template add: %w", err)
	}
	if *from != "" {
		// First the files: a template that can be chosen can be started.
		if err := pullTemplate(ctx, pullRequest{name: name, dataDir: *dataDir, runtime: *rt, replace: *replace, from: *from, sum: *sum, add: true}); err != nil {
			return err
		}
	}
	if there {
		fmt.Fprintf(cliOut, "the server has the template %s already, with this size\n", name)
		return nil
	}
	if _, err := gateway.AddTemplate(ctx, st, req); err != nil {
		if *from != "" {
			return fmt.Errorf("template add: the files are installed, but the server does not have the template yet; run the same command again: %w", err)
		}
		return fmt.Errorf("template add: %w", err)
	}
	fmt.Fprintf(cliOut, "added template %s\n", name)
	if *from == "" {
		fmt.Fprintf(cliErr, "Its files are not installed yet, unless you did that: sp template pull %s --from FILE --sha256 SUM, on each node.\n", name)
	} else {
		fmt.Fprintf(cliErr, "No restart is needed: sp create --template %s\n", name)
	}
	return nil
}

// templateStore opens the store of the server for the command what. It makes no
// new one: in the data directory of a node that joined, nobody would read it.
func templateStore(what, dataDir, dsn string) (store.Store, error) {
	if dsn == "" || dsn == "sqlite" {
		if _, err := os.Stat(filepath.Join(dataDir, "safepit.db")); errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s: there is no safepit.db in %s: run it where the gateway is, after its first start, with its --data-dir (and --store); on a node that joined, sp template pull installs the files", what, dataDir)
		}
	}
	return openKeyStore(dataDir, dsn, true)
}

func cmdTemplateRemove(args []string) error {
	fs := cliFlagSet("template rm")
	dataDir := fs.String("data-dir", defaultDataDir(), "the data directory of the server")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	filesOnly := fs.Bool("files-only", false, "only delete the files of this machine, without looking at the store: for a node that joined, or after a removal over the API")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, rmUsage)
		fmt.Fprintln(cliErr, "Removes a template that sp template add gave this server, with its files, unless a")
		fmt.Fprintln(cliErr, "sandbox, a snapshot or the default of an owner needs it.")
		cliPrintDefaults(fs)
	}
	name, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if name == "" {
		return errors.New(rmUsage)
	}
	if !templates.ValidName(name) {
		return fmt.Errorf("template rm: %q is not a name of a template: %s", name, templates.NameRule)
	}
	if *filesOnly {
		if *dsn != "" {
			return errors.New("template rm: --files-only looks at no store, so it goes without --store")
		}
		return removeFilesOnly(*dataDir, name)
	}
	st, err := templateStore("template rm", *dataDir, *dsn)
	if err != nil {
		return err
	}
	defer st.Close()

	ctx := context.Background()
	dir, err := installedFiles(*dataDir, name)
	if err != nil {
		return fmt.Errorf("template rm: %w; nothing was changed", err)
	}
	if dir != nil {
		defer dir.Close()
	}
	// The row first: from then on no create needs the files.
	err = gateway.RemoveTemplate(ctx, st, name)
	if errors.Is(err, store.ErrNotFound) {
		if dir == nil {
			return fmt.Errorf("template rm: there is no template %q (sp template ls lists them)", name)
		}
		// The gateway may use another store, where the template is in use.
		return fmt.Errorf("template rm: %s has no template %s, but its files are in %s; nothing was changed. If the gateway has another store, name it with --store. "+
			"If the template was removed already, --files-only deletes the files", storeName(*dataDir, *dsn), name, filepath.Join(*dataDir, "templates", name))
	}
	if err != nil {
		return fmt.Errorf("template rm: %w; nothing was changed", err)
	}
	if dir != nil {
		if err := dir.Remove(name); err != nil {
			return fmt.Errorf("template rm: the server does not have the template any more, but its files are still there; run it again with --files-only: %w", err)
		}
	}
	fmt.Fprintf(cliOut, "removed template %s\n", name)
	if nodes, err := st.ListNodes(ctx); err == nil && len(nodes) > 1 {
		fmt.Fprintf(cliErr, "Other nodes still have its files: run sp template rm %s --files-only on each.\n", name)
	}
	return nil
}

func removeFilesOnly(dataDir, name string) error {
	if err := gateway.CheckOwnTemplate(name); err != nil {
		return fmt.Errorf("template rm: %w", err)
	}
	dir, err := installedFiles(dataDir, name)
	if err != nil {
		return fmt.Errorf("template rm: %w; nothing was changed", err)
	}
	if dir == nil {
		return fmt.Errorf("template rm: there are no files of a template %s in %s", name, dataDir)
	}
	defer dir.Close()
	if err := dir.Remove(name); err != nil {
		return fmt.Errorf("template rm: %w", err)
	}
	fmt.Fprintf(cliOut, "removed the files of template %s\n", name)
	return nil
}

// storeName is the store that openCLIStore opens, for a message: a DSN can have a
// password.
func storeName(dataDir, dsn string) string {
	switch {
	case dsn == "" || dsn == "sqlite":
		return filepath.Join(dataDir, "safepit.db")
	case dsn == "file":
		return filepath.Join(dataDir, "state.json")
	case strings.HasPrefix(dsn, "sqlite:"), strings.HasPrefix(dsn, "file:"):
		_, path, _ := strings.Cut(dsn, ":")
		return path
	case strings.HasPrefix(dsn, "postgres"):
		return "the Postgres store"
	}
	return "the store of --store"
}

// installedFiles opens the templates of a data directory if that one has files
// there, which are free to go. Else it returns nil.
func installedFiles(dataDir, name string) (*templates.Dir, error) {
	if _, err := os.Lstat(filepath.Join(dataDir, "templates", name)); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if !pullIsRoot() {
		return nil, errors.New("run it as root on the server (sudo sp template rm …), which its files need")
	}
	dir, err := templates.Open(dataDir)
	if err != nil {
		return nil, err
	}
	if err := dir.CheckUnused(name); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

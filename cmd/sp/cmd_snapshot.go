package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

const snapshotUsage = "usage: sp snapshot save|ls|rm|files|import (sp snapshot <command> -h for flags)"

// cmdSnapshot is about the snapshots of a user, over the API. The one of an
// operator, on the store itself, is sp snapshots.
func cmdSnapshot(args []string) error {
	if len(args) == 0 {
		return errors.New(snapshotUsage)
	}
	switch args[0] {
	case "save":
		return cmdSnapshotSave(args[1:])
	case "ls":
		return cmdSnapshotLs(args[1:])
	case "rm":
		return cmdSnapshotRm(args[1:])
	case "files":
		return cmdSnapshotFiles(args[1:])
	case "import":
		return cmdSnapshotImport(args[1:])
	case "-h", "--help", "help":
		fmt.Fprintln(cliErr, snapshotUsage)
		return nil
	}
	return fmt.Errorf("unknown snapshot command %q\n%s", args[0], snapshotUsage)
}

// apiFlags is a flag set with --url and what -h says.
func apiFlags(name, use string, about ...string) (*flag.FlagSet, *string) {
	fs := cliFlagSet(name)
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, use)
		for _, line := range about {
			fmt.Fprintln(cliErr, line)
		}
		cliPrintDefaults(fs)
	}
	return fs, urlFlag
}

// oneArg is parseOneArg for a command that needs its argument. done: the user
// asked for help.
func oneArg(fs *flag.FlagSet, args []string, use string) (arg string, done bool, err error) {
	arg, err = parseOneArg(fs, args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return "", true, nil
	case err == nil && arg == "":
		err = errors.New(use)
	}
	return arg, false, err
}

func cmdSnapshotSave(args []string) error {
	const use = "usage: sp snapshot save <id> --name NAME [--root-only] [--json] [--url URL]"
	fs, urlFlag := apiFlags("snapshot save", use,
		"Keeps a sandbox under a name: its files and, without --root-only, its memory with",
		"the running programs. The sandbox goes on. Prints the id of the snapshot.")
	name := fs.String("name", "", "name of the snapshot: lower case letters, digits, '.', '_' and '-'")
	rootOnly := fs.Bool("root-only", false, "only the files: smaller, and sandboxes made of it may have another size")
	jsonOut := fs.Bool("json", false, "print the snapshot as JSON")
	id, done, err := oneArg(fs, args, use)
	if done || err != nil {
		return err
	}
	if *name == "" {
		return errors.New("--name is required\n" + use)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	sn, err := c.SaveSnapshot(context.Background(), id, proto.SaveSnapshotRequest{Name: *name, RootOnly: *rootOnly})
	if err != nil {
		return cliError(base, err)
	}
	return printSnapshot(sn, *jsonOut)
}

func printSnapshot(sn proto.Snapshot, asJSON bool) error {
	if asJSON {
		return writeJSON(cliOut, sn)
	}
	_, err := fmt.Fprintln(cliOut, sanitizeCell(sn.ID))
	return err
}

func cmdSnapshotLs(args []string) error {
	const use = "usage: sp snapshot ls [--json | -q] [--url URL]"
	fs, urlFlag := apiFlags("snapshot ls", use, "Lists your snapshots.")
	jsonOut := fs.Bool("json", false, "print the snapshots as JSON")
	quiet := fs.Bool("q", false, "print only the names, one per line")
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(use)
	}
	if *jsonOut && *quiet {
		return errors.New("choose one of --json and -q")
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	list, err := c.ListSnapshots(context.Background())
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, list)
	}
	if *quiet {
		for _, sn := range list {
			if _, err := fmt.Fprintln(cliOut, sanitizeCell(sn.Name)); err != nil {
				return err
			}
		}
		return nil
	}
	now := time.Now()
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tHAS\tTEMPLATE\tFROM\tSIZE\tAGE")
	for _, sn := range list {
		has, from := "files+memory", sn.SandboxID
		if sn.RootOnly {
			has = "files"
		}
		if sn.Image != "" {
			from = sn.Image
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", sanitizeCell(sn.Name), sanitizeCell(sn.State), has, sanitizeCell(sn.Template),
			sanitizeCell(from), mebibytes(sn.SizeBytes), humanDuration(now.Sub(sn.CreatedAt)))
	}
	return tw.Flush()
}

func cmdSnapshotRm(args []string) error {
	const use = "usage: sp snapshot rm [--url URL] <name>..."
	fs, urlFlag := apiFlags("snapshot rm", use, "Deletes snapshots. The sandboxes made of them stay.")
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New(use)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range fs.Args() {
		if err := c.DeleteSnapshot(context.Background(), name); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", sanitizeCell(name), cliError(base, err)))
			continue
		}
		fmt.Fprintln(cliOut, sanitizeCell(name))
	}
	return errors.Join(errs...)
}

func cmdSnapshotFiles(args []string) error {
	const use = "usage: sp snapshot files [--json] [--url URL] <name> [PATH]"
	fs, urlFlag := apiFlags("snapshot files", use,
		"Lists a directory of a snapshot (default /), without starting a sandbox. On gVisor a",
		"directory that only the template has is there too.")
	jsonOut := fs.Bool("json", false, "print the files as JSON")
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return errors.New(use)
	}
	path := "/"
	if fs.NArg() == 2 {
		path = fs.Arg(1)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	list, err := c.SnapshotFiles(context.Background(), fs.Arg(0), path)
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, list)
	}
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', tabwriter.AlignRight)
	for _, f := range list {
		name := sanitizeCell(f.Name)
		if f.IsDir {
			name += "/"
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t %s\n", sanitizeCell(f.Mode), f.Size, f.ModTime.Local().Format("2006-01-02 15:04"), name)
	}
	return tw.Flush()
}

// importPoll is how often cmdSnapshotImport asks how it goes; shorter in tests.
var importPoll = time.Second

func cmdSnapshotImport(args []string) error {
	const use = "usage: sp snapshot import <image> --name NAME [--template NAME] [--vcpus N] [--memory SIZE] [--disk SIZE] [--no-wait] [--json] [--url URL]"
	fs, urlFlag := apiFlags("snapshot import", use,
		"Makes a snapshot with the files of a public Docker or OCI image, which the server",
		"downloads. Its ENV is the environment of the sandboxes made of it; its ENTRYPOINT and",
		"CMD are not run. Prints the id of the snapshot.")
	name := fs.String("name", "", "name of the snapshot: lower case letters, digits, '.', '_' and '-'")
	template := fs.String("template", "", "the template whose guest-agent goes in it (default: the server's default one)")
	req := proto.ImportSnapshotRequest{}
	sizeFlags(fs, "of the sandboxes made of it that ask for no size: ", &req.VCPUs, &req.MemoryMiB, &req.DiskMiB)
	noWait := fs.Bool("no-wait", false, "return once it has started")
	jsonOut := fs.Bool("json", false, "print the snapshot as JSON")
	image, done, err := oneArg(fs, args, use)
	if done || err != nil {
		return err
	}
	if *name == "" {
		return errors.New("--name is required\n" + use)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	req.Image, req.Name, req.Template = image, *name, *template
	sn, err := c.ImportSnapshot(ctx, req)
	if err != nil {
		return cliError(base, err)
	}
	if !*noWait {
		if sn, err = waitImport(ctx, c, sn); err != nil {
			return cliError(base, err)
		}
	}
	return printSnapshot(sn, *jsonOut)
}

func waitImport(ctx context.Context, c *client.Client, sn proto.Snapshot) (proto.Snapshot, error) {
	fmt.Fprintf(cliErr, "importing %s...\n", sanitizeCell(sn.Image))
	misses := 0
	for {
		switch sn.State {
		case proto.SnapshotReady:
			return sn, nil
		case proto.SnapshotCreating:
		default:
			return sn, fmt.Errorf("the import failed: %s", sanitizeCell(sn.Error))
		}
		time.Sleep(importPoll)
		next, err := soon(ctx, func(ctx context.Context) (proto.Snapshot, error) { return c.GetSnapshot(ctx, sn.ID) })
		if err == nil {
			sn, misses = next, 0
			continue
		}
		var ae *client.APIError
		if misses++; misses > maxMisses || errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound {
			return sn, err
		}
	}
}

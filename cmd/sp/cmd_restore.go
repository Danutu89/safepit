package main

import (
	"context"
	"errors"
	"fmt"
)

func cmdRestore(args []string) error {
	const use = "usage: sp restore <id> --snapshot NAME [--yes] [--url URL]"
	fs, urlFlag := apiFlags("restore", use,
		"Puts a snapshot in the place of what a sandbox has now. The sandbox keeps its id,",
		"settings and preview links. Its files and programs of now are lost, for good.",
		"If it fails, the sandbox stays as it is.")
	snapshot := fs.String("snapshot", "", "name or id of the snapshot")
	yes := fs.Bool("yes", false, "do not ask first")
	fs.BoolVar(yes, "y", false, "the same as --yes")
	id, done, err := oneArg(fs, args, use)
	if done || err != nil {
		return err
	}
	if *snapshot == "" {
		return errors.New("--snapshot is required\n" + use)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if !*yes {
		sn, err := c.GetSnapshot(ctx, *snapshot)
		if err != nil {
			return cliError(base, err)
		}
		fmt.Fprintf(cliErr, "Restore %s to the snapshot %s of %s?\nAll that changed in the sandbox since then is lost.\n",
			sanitizeCell(id), sanitizeCell(sn.Name), sn.CreatedAt.Local().Format("2006-01-02 15:04"))
		if err := askYes("Go on? [y/N] "); err != nil {
			return err
		}
	}
	sb, err := c.RestoreSandbox(ctx, id, *snapshot)
	if err != nil {
		return cliError(base, err)
	}
	_, err = fmt.Fprintln(cliOut, sanitizeCell(sb.ID))
	return err
}

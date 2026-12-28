package main

import (
	"context"
	"fmt"

	"github.com/Danutu89/safepit/internal/proto"
)

func cmdFork(args []string) error {
	const use = "usage: sp fork <id> [--count N] [--elsewhere] [--metadata K=V]... [--json] [--url URL]"
	fs, urlFlag := apiFlags("fork", use,
		"Copies a sandbox as it is now, with its memory and running programs. Several copies",
		"are of the same moment, and either all of them are made or none. Prints their ids.",
		"They have fork_of=<id> in their metadata: sp ls --meta fork_of=<id>")
	count := fs.Int("count", 1, fmt.Sprintf("how many copies, up to %d", proto.MaxForks))
	elsewhere := fs.Bool("elsewhere", false, "make those that don't fit on the server of the sandbox on others (needs a snapshot store that they share)")
	var metaFlags cliKVFlag
	fs.Var(&metaFlags, "metadata", "metadata KEY=VALUE (repeatable; default: that of the sandbox)")
	jsonOut := fs.Bool("json", false, "print the sandboxes as a JSON list")
	id, done, err := oneArg(fs, args, use)
	if done || err != nil {
		return err
	}
	if *count < 1 || *count > proto.MaxForks {
		return fmt.Errorf("--count must be from 1 to %d", proto.MaxForks)
	}
	meta, err := cliParseKV(metaFlags, "--metadata")
	if err != nil {
		return err
	}
	req := proto.ForkRequest{Metadata: meta, Count: *count}
	if *elsewhere {
		req.Elsewhere = proto.ForkElsewhere
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	list, err := c.ForkSandbox(context.Background(), id, req)
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, list)
	}
	for _, sb := range list {
		if _, err := fmt.Fprintln(cliOut, sanitizeCell(sb.ID)); err != nil {
			return err
		}
	}
	return nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

func cmdRm(args []string) error {
	fs := cliFlagSet("rm")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp rm [--url URL] <id>...")
		fmt.Fprintln(cliErr, "Destroys sandboxes. Continues after a failure and exits non-zero if any failed.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: sp rm [--url URL] <id>...")
	}
	for _, id := range fs.Args() {
		// A flag after the first id is not parsed. Deleting on the default
		// gateway while --url named another one must not happen.
		if strings.HasPrefix(id, "-") {
			return fmt.Errorf("flags go before the ids: sp rm %s ... <id>", sanitizeCell(id))
		}
	}
	base, key, err := cliResolveConn(*urlFlag)
	if err != nil {
		return err
	}
	c, err := cliNewClient(base, key)
	if err != nil {
		return err
	}
	ctx := context.Background()
	failed := 0
	for _, id := range fs.Args() {
		if err := c.DeleteSandbox(ctx, id); err != nil {
			fmt.Fprintf(cliErr, "sp: rm %s: %v\n", sanitizeCell(id), cliError(base, err))
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d sandbox(es) could not be removed", failed, fs.NArg())
	}
	return nil
}

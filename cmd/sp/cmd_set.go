package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const setUsage = "usage: sp set <id> [--name N] [--timeout D|never] [--restart no|always] [--json] [--url URL]"

func cmdSet(args []string) error {
	fs := cliFlagSet("set")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	jsonOut := fs.Bool("json", false, "print the full sandbox as JSON")
	var req proto.UpdateSandboxRequest
	fs.Func("name", "what to call it, for people; \"\" removes the name", func(s string) error {
		req.Name = &s
		return nil
	})
	fs.Func("timeout", "delete it this long from now, e.g. 30m or 24h; never: keep it", func(s string) error {
		sec := 0
		if s != "never" {
			d, err := time.ParseDuration(s)
			if err != nil || d < time.Second {
				return errors.New("want a time of at least 1s, like 30m or 24h, or never")
			}
			sec = int(d / time.Second)
		}
		req.TimeoutSec = &sec
		return nil
	})
	restart := restartFlag(fs)
	fs.Usage = func() {
		fmt.Fprintln(cliErr, setUsage)
		fmt.Fprintln(cliErr, "Changes the name of a sandbox, when it is deleted, or whether it starts again by itself.")
		fmt.Fprintln(cliErr, "It may be paused, and stays so; with --restart always one that sleeps for being idle wakes.")
		cliPrintDefaults(fs)
	}
	id, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New(setUsage)
	}
	about := req != (proto.UpdateSandboxRequest{})
	if !about && *restart == "" {
		return errors.New("nothing to change: give --name, --timeout or --restart")
	}
	if about && *restart != "" {
		return errors.New("--restart goes in a command of its own, without --name and --timeout")
	}
	if *restart != "" {
		req.RestartPolicy = restart
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	sb, err := c.UpdateSandbox(context.Background(), id, req)
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, sb)
	}
	if req.RestartPolicy != nil {
		says := " does not start again when its machine ends"
		if sb.RestartPolicy == proto.RestartAlways {
			says = " starts again on its disk when its server restarts or its machine ends. What is in memory is lost then"
		}
		fmt.Fprintln(cliErr, sanitizeCell(sb.ID)+says)
		return nil
	}
	says := sanitizeCell(sb.ID) + " has no name"
	if sb.Name != "" {
		says = fmt.Sprintf("%s is %q", sanitizeCell(sb.ID), sb.Name)
	}
	if sb.ExpiresAt == nil {
		says += " and is not deleted by itself"
	} else {
		says += " and is deleted " + humanUntil(time.Until(*sb.ExpiresAt))
	}
	fmt.Fprintln(cliErr, says)
	return nil
}

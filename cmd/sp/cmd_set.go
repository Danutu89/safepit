package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const setUsage = "usage: sp set <id> [--name N] [--timeout D|never] [--idle-pause D|never|default] [--json] [--url URL]"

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
	idlePauseFlag(fs, func(sec int) { req.IdlePauseSec = &sec })
	fs.Usage = func() {
		fmt.Fprintln(cliErr, setUsage)
		fmt.Fprintln(cliErr, "Changes the name of a sandbox, when it is deleted, or after how long it is paused. It may be paused, and stays so.")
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
	if req == (proto.UpdateSandboxRequest{}) {
		return errors.New("nothing to change: give at least one of --name, --timeout and --idle-pause")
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
	says := sanitizeCell(sb.ID) + " has no name"
	if sb.Name != "" {
		says = fmt.Sprintf("%s is %q", sanitizeCell(sb.ID), sb.Name)
	}
	if sb.ExpiresAt == nil {
		says += " and is not deleted by itself"
	} else {
		says += " and is deleted " + humanUntil(time.Until(*sb.ExpiresAt))
	}
	switch {
	case req.IdlePauseSec == nil:
	case sb.IdlePauseSec == proto.NeverPause:
		says += "; it is not paused for being idle"
	case sb.IdlePauseSec > 0:
		says += "; it is paused after " + humanDuration(time.Duration(sb.IdlePauseSec)*time.Second) + " without a call"
	default:
		says += "; it is paused as its server does"
	}
	fmt.Fprintln(cliErr, says)
	return nil
}

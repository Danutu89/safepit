package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

func cmdPause(args []string) error {
	return pauseOrResume("pause", args, (*client.Client).Pause,
		"Pauses a sandbox until \"sp resume\". No command, file copy, preview or SSH",
		"connection wakes it, as they do with one that was paused for being idle.")
}

func cmdResume(args []string) error {
	return pauseOrResume("resume", args, (*client.Client).Resume,
		"Makes a paused sandbox run, whoever paused it.")
}

func pauseOrResume(name string, args []string, call func(*client.Client, context.Context, string) (proto.Sandbox, error), about ...string) error {
	fs := cliFlagSet(name)
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	use := "usage: sp " + name + " [--url URL] <id>"
	fs.Usage = func() {
		fmt.Fprintln(cliErr, use)
		for _, l := range about {
			fmt.Fprintln(cliErr, l)
		}
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New(use)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	sb, err := call(c, context.Background(), fs.Arg(0))
	if err != nil {
		return cliError(base, err)
	}
	fmt.Fprintln(cliOut, sanitizeCell(sb.State))
	return nil
}

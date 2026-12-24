package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

const (
	// desktopUser, desktopPort and the desktop command are the contract with
	// templates/desktop.
	desktopUser = "dev"
	desktopPort = 6080
	// desktopStartMs is above what the command itself waits for.
	desktopStartMs = 60_000
)

// cmdDesktop is `sp desktop`: it starts the desktop and prints its link.
func cmdDesktop(args []string) error {
	fs := cliFlagSet("desktop")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	stop := fs.Bool("stop", false, "stop the desktop and the programs open on it")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp desktop [flags] <id>")
		fmt.Fprintln(cliErr, "Starts the desktop of a sandbox made from the desktop template and prints the")
		fmt.Fprintln(cliErr, "link that opens it in a browser. Whoever has the link controls the desktop.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: sp desktop [flags] <id>")
	}
	id := fs.Arg(0)
	base, key, err := cliResolveConn(*urlFlag)
	if err != nil {
		return err
	}
	c, err := cliNewClient(base, key)
	if err != nil {
		return err
	}
	ctx, cancel := execSignalContext()
	defer cancel()
	action := "start"
	if *stop {
		action = "stop"
	}
	res, err := c.Exec(ctx, id, proto.ExecRequest{Cmd: []string{"desktop", action}, User: desktopUser, TimeoutMs: desktopStartMs})
	var apiErr *client.APIError
	switch {
	case errors.As(err, &apiErr) && strings.Contains(apiErr.Message, "there is no user"),
		err == nil && strings.Contains(res.Error, "executable file not found"):
		return fmt.Errorf("sandbox %s has no desktop: create one with sp create --template desktop", id)
	case err != nil:
		return cliError(base, err)
	case res.TimedOut:
		return fmt.Errorf("desktop %s: no answer after %d s", action, desktopStartMs/1000)
	case res.Error != "":
		return fmt.Errorf("desktop %s: %s", action, res.Error)
	case res.ExitCode != 0:
		return fmt.Errorf("desktop %s failed with exit code %d: %s", action, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	if *stop {
		return nil
	}
	link, err := c.PreviewURL(ctx, id, desktopPort)
	if err != nil {
		return cliError(base, err)
	}
	fmt.Fprintln(cliOut, link)
	return nil
}

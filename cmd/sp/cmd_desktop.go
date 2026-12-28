package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// desktopStartMs is above what the desktop command itself waits for.
const desktopStartMs = 60_000

// cmdDesktop is `sp desktop`: it starts the desktop and prints a link to it.
func cmdDesktop(args []string) error {
	if len(args) > 0 && args[0] == "screenshot" {
		return cmdDesktopScreenshot(args[1:])
	}
	fs := cliFlagSet("desktop")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	stop := fs.Bool("stop", false, "stop the desktop and the programs open on it")
	stream := fs.Bool("stream", false, "print a link to share or to put in an <iframe>: it expires and can be revoked")
	viewOnly := fs.Bool("view-only", true, "with --stream: who has the link can only watch (--view-only=false: controls the desktop too)")
	ttl := fs.Duration("ttl", proto.DefaultDesktopStreamTTL*time.Second, "with --stream: how long the link works, from 1m to 24h")
	revoke := fs.Bool("revoke", false, "end all the --stream links of the sandbox now and disconnect who uses them")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp desktop [flags] <id>")
		fmt.Fprintln(cliErr, "       sp desktop screenshot [-o FILE] <id>")
		fmt.Fprintln(cliErr, "Starts the desktop of a sandbox made from the desktop or t3os template and prints the")
		fmt.Fprintln(cliErr, "link that opens it in a browser. Whoever has that link controls the desktop; share one")
		fmt.Fprintln(cliErr, "made with --stream instead.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: sp desktop [flags] <id>")
	}
	ofStream := false
	fs.Visit(func(f *flag.Flag) { ofStream = ofStream || f.Name == "view-only" || f.Name == "ttl" })
	switch {
	case *stop && *stream, *stop && *revoke, *stream && *revoke:
		return errors.New("use one of --stop, --stream and --revoke")
	case ofStream && !*stream:
		// Without this they'd print the link that controls the desktop for good.
		return errors.New("--view-only and --ttl are for a link made with --stream")
	case *ttl < proto.MinDesktopStreamTTL*time.Second || *ttl > proto.MaxDesktopStreamTTL*time.Second:
		return errors.New("--ttl must be from 1m to 24h")
	}
	id := fs.Arg(0)
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx, cancel := execSignalContext()
	defer cancel()
	switch {
	case *stop:
		return desktopCommand(ctx, base, c, id, "stop")
	case *revoke:
		if err := c.RevokeDesktopStreams(ctx, id); err != nil {
			return cliError(base, err)
		}
		return nil
	}
	if err := desktopCommand(ctx, base, c, id, "start"); err != nil {
		return err
	}
	if *stream {
		link, err := c.DesktopStream(ctx, id, proto.DesktopStreamRequest{ViewOnly: viewOnly, TTLSec: int(*ttl / time.Second)})
		if err != nil {
			return cliError(base, err)
		}
		fmt.Fprintln(cliOut, link.URL)
		return nil
	}
	link, err := c.PreviewURL(ctx, id, proto.DesktopPort)
	if err != nil {
		return cliError(base, err)
	}
	fmt.Fprintln(cliOut, link)
	return nil
}

// desktopCommand starts or stops the desktop with the command of the template,
// which every image has, also those older than the desktop API.
func desktopCommand(ctx context.Context, base string, c *client.Client, id, action string) error {
	res, err := c.Exec(ctx, id, proto.ExecRequest{Cmd: []string{proto.DesktopCommand, action}, User: proto.DesktopUser, TimeoutMs: desktopStartMs})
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
	return nil
}

// cmdDesktopScreenshot is `sp desktop screenshot`.
func cmdDesktopScreenshot(args []string) error {
	const usage = "usage: sp desktop screenshot [-o FILE] <id>"
	fs := cliFlagSet("desktop screenshot")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	out := fs.String("o", "", "write the image to this file (default: standard output)")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, usage)
		fmt.Fprintln(cliErr, "Takes a PNG picture of the running desktop of a sandbox.")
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
		return errors.New(usage)
	}
	if f, ok := cliOut.(*os.File); ok && *out == "" && isTerminal(f.Fd()) {
		return errors.New("not writing an image to the terminal: use -o FILE")
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx, cancel := execSignalContext()
	defer cancel()
	img, err := c.DesktopScreenshot(ctx, id)
	if err != nil {
		return cliError(base, err)
	}
	if *out != "" {
		return os.WriteFile(*out, img, 0o600)
	}
	_, err = cliOut.Write(img)
	return err
}

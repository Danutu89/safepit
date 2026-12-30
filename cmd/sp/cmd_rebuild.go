package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// rebuildPoll is how often cmdRebuild asks how it goes; shorter in tests.
var rebuildPoll = time.Second

func cmdRebuild(args []string) error {
	fs := cliFlagSet("rebuild")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	yes := fs.Bool("y", false, "do not ask first")
	noWait := fs.Bool("no-wait", false, "return once it has started")
	var keep []string
	fs.Func("keep", "keep the files of this absolute path too (repeatable)", func(p string) error {
		keep = append(keep, p)
		return nil
	})
	const use = "usage: sp rebuild [--keep PATH]... [-y] [--no-wait] [--url URL] <id>"
	fs.Usage = func() {
		fmt.Fprintln(cliErr, use)
		fmt.Fprintln(cliErr, "Gives a sandbox the system that its template has now. The id, the settings and")
		fmt.Fprintf(cliErr, "%s stay; anything else that was installed or\n", strings.Join(proto.RebuildKeeps, ", "))
		fmt.Fprintln(cliErr, "changed in it is lost, and its programs stop. If it fails, the old system stays.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New(use)
	}
	id := fs.Arg(0)
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if !*yes {
		sb, err := c.GetSandbox(ctx, id)
		if err != nil {
			return cliError(base, err)
		}
		kept := append(append([]string{}, proto.RebuildKeeps...), keep...)
		fmt.Fprintf(cliErr, "Rebuild %s from the template %s?\nIts programs stop. Only these files stay: %s\n",
			sanitizeCell(sb.ID), sanitizeCell(sb.Template), sanitizeCell(strings.Join(kept, ", ")))
		if err := askYes("Go on? [y/N] "); err != nil {
			return err
		}
	}
	sb, err := c.RebuildSandbox(ctx, id, proto.RebuildRequest{Keep: keep})
	if err != nil {
		return cliError(base, err)
	}
	if *noWait {
		return nil
	}
	return waitRebuild(ctx, base, c, sb)
}

// askYes is nil only for a yes at a terminal.
func askYes(question string) error {
	if in, ok := cliIn.(*os.File); ok && !isTerminal(in.Fd()) {
		return errors.New("there is no terminal to ask on: pass -y if that is fine")
	}
	fmt.Fprint(cliErr, question)
	line, err := bufio.NewReader(cliIn).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	return errors.New("nothing was changed")
}

// maxMisses is how many answers in a row may fail, or come without the word of
// the sandbox's node: the rebuild goes on while the server is away for a moment.
const maxMisses = 10

func waitRebuild(ctx context.Context, base string, c *client.Client, sb proto.Sandbox) error {
	step, misses, answered := "", 0, true
	for {
		switch r := sb.Rebuild; {
		case !answered: // sb is from before
		case sb.State == proto.StateLost:
			return fmt.Errorf("sandbox %s was lost: %s", sanitizeCell(sb.ID), sanitizeCell(sb.StateReason))
		case r == nil:
			if misses++; misses > maxMisses {
				return errors.New("the server no longer knows of the rebuild (did its node restart?): see sp ls")
			}
		case r.State == proto.RebuildDone:
			if r.Kind == proto.RebuildResize {
				sayResized(sb)
				return nil
			}
			fmt.Fprintf(cliErr, "%s is rebuilt, with %d MiB of its files\n", sanitizeCell(sb.ID), r.CopiedBytes>>20)
			return nil
		case r.State == proto.RebuildFailed:
			if r.Kind == proto.RebuildResize {
				return fmt.Errorf("the restart failed while %s: %s\nThe sandbox still has its old size and all of its files; its programs may have to be started again, except the template's services",
					sanitizeCell(r.Step), sanitizeCell(r.Error))
			}
			return fmt.Errorf("the rebuild failed while %s: %s\nThe sandbox still has its old system and files; programs that were stopped have to be started again, except the template's services",
				sanitizeCell(r.Step), sanitizeCell(r.Error))
		default:
			misses = 0
			if r.Step != step {
				step = r.Step
				fmt.Fprintln(cliErr, sanitizeCell(step)+"...")
			}
		}
		time.Sleep(rebuildPoll)
		next, err := soon(ctx, func(ctx context.Context) (proto.Sandbox, error) { return c.GetSandbox(ctx, sb.ID) })
		var ae *client.APIError
		if answered = err == nil; answered {
			sb = next
			continue
		}
		if misses++; misses > maxMisses || errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound {
			return cliError(base, err)
		}
	}
}

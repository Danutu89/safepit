package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
)

// parseMixed parses flags that may come before, between and after the arguments,
// which it returns.
func parseMixed(fs *flag.FlagSet, args []string) (pos []string, done bool, err error) {
	for {
		if done, err := cliParse(fs, args); done || err != nil {
			return nil, done, err
		}
		if fs.NArg() == 0 {
			return pos, false, nil
		}
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
}

func cmdHistory(args []string) error {
	fs := cliFlagSet("history")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	jsonOut := fs.Bool("json", false, "print the records as JSON")
	const use = "usage: sp history [--json] <id>"
	fs.Usage = func() {
		fmt.Fprintln(cliErr, use)
		fmt.Fprintln(cliErr, "Lists what ran in a sandbox through exec, the newest first. A paused sandbox")
		fmt.Fprintln(cliErr, "stays paused. \"sp output\" shows what a command printed.")
		cliPrintDefaults(fs)
	}
	pos, done, err := parseMixed(fs, args)
	if done || err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(use)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	list, err := c.ExecHistory(context.Background(), pos[0])
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, list)
	}
	now := time.Now()
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tAGE\tTIME\tRESULT\tBY\tCOMMAND")
	for _, r := range list {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", sanitizeCell(r.ID), humanDuration(now.Sub(r.StartedAt)),
			(time.Duration(r.DurationMs) * time.Millisecond).String(), sanitizeCell(execOutcome(r)), sanitizeCell(execClient(r)), sanitizeCell(execCommand(r, 80)))
	}
	return tw.Flush()
}

// execOutcome says in a word or two how a command ended.
func execOutcome(r proto.ExecRecord) string {
	switch {
	case r.State == proto.ExecBackground:
		return fmt.Sprintf("background, pid %d", r.PID)
	case r.State != proto.ExecExited || r.ExitCode == nil:
		return r.State
	case r.OOMKilled:
		return "out of memory"
	case r.TimedOut:
		return "timed out"
	case *r.ExitCode < 0:
		return "failed"
	}
	if r.OOMKills > 0 {
		return fmt.Sprintf("exit %d, %d out of memory", *r.ExitCode, r.OOMKills)
	}
	return fmt.Sprintf("exit %d", *r.ExitCode)
}

// execClient names the program that ran a command.
func execClient(r proto.ExecRecord) string {
	if r.By == nil {
		return "-"
	}
	return clientName(r.By.Client)
}

func clientName(c *proto.ClientInfo) string {
	if c == nil {
		return "-"
	}
	return cmp.Or(c.Name, c.Kind, "-")
}

// execCommand is a command on one line of at most limit characters.
func execCommand(r proto.ExecRecord, limit int) string {
	s := r.Shell
	if s == "" {
		s = strings.Join(r.Cmd, " ")
	}
	s = strings.Join(strings.Fields(s), " ")
	if cut := utf8.RuneCountInString(s) > limit; cut || r.CmdTruncated {
		if cut {
			s = string([]rune(s)[:limit])
		}
		s += "…"
	}
	return s
}

func cmdOutput(args []string) error {
	fs := cliFlagSet("output")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	jsonOut := fs.Bool("json", false, "print the record and the output as JSON")
	const use = "usage: sp output [--json] <id> [exec-id]"
	fs.Usage = func() {
		fmt.Fprintln(cliErr, use)
		fmt.Fprintln(cliErr, "Prints the end of what a command printed, to stdout and stderr as it did: the")
		fmt.Fprintln(cliErr, "newest command, or the one with this id in \"sp history\". A paused sandbox")
		fmt.Fprintln(cliErr, "stays paused.")
		cliPrintDefaults(fs)
	}
	pos, done, err := parseMixed(fs, args)
	if done || err != nil {
		return err
	}
	if len(pos) != 1 && len(pos) != 2 {
		return errors.New(use)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx := context.Background()
	id := pos[0]
	var exec string
	if len(pos) == 2 {
		exec = pos[1]
	} else {
		list, err := c.ExecHistory(ctx, id)
		if err != nil {
			return cliError(base, err)
		}
		if len(list) == 0 {
			return errors.New("nothing ran in this sandbox through exec yet")
		}
		exec = list[0].ID
	}
	out, err := c.ExecOutput(ctx, id, exec)
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		return writeJSON(cliOut, out)
	}
	if out.State == proto.ExecBackground {
		fmt.Fprintf(cliErr, "sp: the command runs in the background (pid %d): its output is in the sandbox, not here\n", out.PID)
	}
	if out.Truncated {
		fmt.Fprintln(cliErr, "sp: this is only the end of the output, or none of it if it is too old")
	}
	if _, err := io.WriteString(cliOut, out.Stdout); err != nil {
		return err
	}
	_, err = io.WriteString(cliErr, out.Stderr)
	return err
}

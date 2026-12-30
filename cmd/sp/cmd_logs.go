package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// logsPoll is how often sp logs --all -f asks for more.
var logsPoll = time.Second

// cmdLogs is sp logs. Without --all it is sp jobs logs, which asks the sandbox.
func cmdLogs(args []string) (int, error) {
	fs := cliFlagSet("logs")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	all := fs.Bool("all", false, "what all start hooks and background processes printed, as the server keeps it")
	follow := fs.Bool("f", false, "go on until the job ends, or with --all until the sandbox is gone")
	tail := fs.Int("tail", 0, fmt.Sprintf("with --all: only the newest entries, up to %d; each is what one process printed within a moment (0 = all that is kept)", proto.MaxLogEntries))
	names := fs.Bool("t", false, "with --all: begin each line with its time and what printed it")
	jsonOut := fs.Bool("json", false, "with --all: print each entry as a line of JSON")
	const use = "usage: sp logs [-f] <id> [job]\n       sp logs --all [-f] [-t] [--tail=N] [--json] <id>"
	fs.Usage = func() {
		fmt.Fprintln(cliErr, use)
		fmt.Fprintln(cliErr, "Prints what a job wrote, or the job that was started last, as sp jobs logs does.")
		fmt.Fprintln(cliErr, "With --all, what every start hook and background process of the sandbox printed:")
		fmt.Fprintln(cliErr, "that wakes nothing, and works for a while after the sandbox is gone.")
		cliPrintDefaults(fs)
	}
	pos, done, err := parseMixed(fs, args)
	if done {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	if !*all {
		if *tail != 0 || *names || *jsonOut {
			return 1, errors.New("-t, --tail and --json need --all")
		}
		return cmdJobs(append([]string{"logs", "--url=" + *urlFlag, "-f=" + strconv.FormatBool(*follow)}, pos...))
	}
	if len(pos) != 1 {
		return 1, errors.New(use)
	}
	if *tail < 0 || *tail > proto.MaxLogEntries {
		return 1, fmt.Errorf("--tail must be from 0 to %d", proto.MaxLogEntries)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return 1, err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	p := &logPrinter{names: *names, json: *jsonOut, clean: *names}
	if f, ok := cliOut.(*os.File); ok && isTerminal(f.Fd()) {
		p.clean = true
	}
	if err := p.run(ctx, c, pos[0], *tail, *follow); err != nil && ctx.Err() == nil {
		return 1, cliError(base, err)
	}
	return 0, nil
}

type logPrinter struct {
	names, json bool
	clean       bool   // control characters are escaped
	last        string // what printed the line that has no end yet
}

func (p *logPrinter) run(ctx context.Context, c *client.Client, id string, tail int, follow bool) error {
	after, limit := "0", proto.MaxLogEntries
	if tail > 0 {
		after, limit = "", tail
	}
	for {
		page, err := c.Logs(ctx, id, after, limit)
		if err != nil {
			return err
		}
		if page.Missed {
			fmt.Fprintln(cliErr, "sp: some of the output was deleted before it could be read")
		}
		for _, e := range page.Entries {
			if err := p.print(e); err != nil {
				return err
			}
		}
		after, limit = page.Cursor, proto.MaxLogEntries
		if page.More {
			continue
		}
		if !follow || page.Ended {
			return p.endLine()
		}
		if err := pause(ctx, logsPoll); err != nil {
			return err
		}
	}
}

func (p *logPrinter) print(e proto.LogEntry) error {
	if p.json {
		return json.NewEncoder(cliOut).Encode(e)
	}
	who := fmt.Sprintf("%s[%d]", e.Source, e.PID)
	if e.Lost > 0 || p.last != who {
		if err := p.endLine(); err != nil {
			return err
		}
	}
	if e.Lost > 0 {
		fmt.Fprintf(cliErr, "sp: %d bytes of %s are missing here: it printed too fast\n", e.Lost, sanitizeCell(who))
	}
	text := e.Text
	if p.clean {
		text = cleanLines(text)
	}
	if p.names {
		head := e.Time.Local().Format("2006-01-02 15:04:05 ") + sanitizeCell(who) + ": "
		var b strings.Builder
		for line := range strings.Lines(text) {
			if p.last == "" {
				b.WriteString(head)
			}
			b.WriteString(line)
			if p.last = who; strings.HasSuffix(line, "\n") {
				p.last = ""
			}
		}
		text = b.String()
	} else if p.last = who; strings.HasSuffix(text, "\n") {
		p.last = ""
	}
	_, err := io.WriteString(cliOut, text)
	return err
}

// cleanLines escapes what could act on a terminal: whoever controls the sandbox
// chose the text.
func cleanLines(text string) string {
	var b strings.Builder
	for line := range strings.Lines(text) {
		line, ended := strings.CutSuffix(line, "\n")
		if ended {
			line = strings.TrimSuffix(line, "\r")
		}
		for i, part := range strings.Split(line, "\t") {
			if i > 0 {
				b.WriteByte('\t')
			}
			b.WriteString(sanitizeCell(part))
		}
		if ended {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// endLine ends a line that its process has not ended.
func (p *logPrinter) endLine() error {
	if p.last == "" {
		return nil
	}
	p.last = ""
	_, err := io.WriteString(cliOut, "\n")
	return err
}

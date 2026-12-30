package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// A job is a background process of a sandbox, known by its PID there.

const jobsUsage = `usage: sp jobs ls [--json] <id>
       sp jobs logs [-f] <id> [job]
       sp jobs wait <id> [job]
       sp jobs kill <id> <job>`

// jobsPoll is how often a command asks again; shorter in tests.
var jobsPoll = 500 * time.Millisecond

// startJob is `sp exec --background`, with the exit codes of sp exec.
func startJob(ctx context.Context, base string, c *client.Client, id string, req proto.ExecRequest) (int, error) {
	req.Background = true
	res, err := c.Exec(ctx, id, req)
	if err != nil {
		return startErrorExit(err), cliError(base, err)
	}
	if res.PID == 0 {
		return cmp.Or(startExit(res.Error), 1), sanitizeError(errors.New("the command did not start: " + cmp.Or(res.Error, "no reason given")))
	}
	if _, err := fmt.Fprintln(cliOut, res.PID); err != nil {
		return exitTrouble, err
	}
	return 0, nil
}

func cmdJobs(args []string) (int, error) {
	if len(args) == 0 {
		return 1, errors.New(jobsUsage)
	}
	what := args[0]
	fs := cliFlagSet("jobs " + what)
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	about, jsonOut, follow := "", new(bool), new(bool)
	switch what {
	case "ls":
		about = "Lists the background processes of a sandbox."
		jsonOut = fs.Bool("json", false, "print them as JSON")
	case "logs":
		about = "Prints what a job wrote, or the job that was started last. A log keeps the last 4 to 8 MiB."
		follow = fs.Bool("f", false, "go on until the job ends")
	case "wait":
		about = "Waits until a job ends, or all that run, and exits with its exit code: the first that isn't 0."
	case "kill":
		about = "Kills a job with all that it started."
	case "-h", "-help", "--help", "help":
		fmt.Fprintln(cliErr, jobsUsage)
		return 0, nil
	default:
		return 1, fmt.Errorf("jobs: unknown command %q\n%s", what, jobsUsage)
	}
	fs.Usage = func() {
		fmt.Fprintln(cliErr, jobsUsage)
		fmt.Fprintln(cliErr, about)
		cliPrintDefaults(fs)
	}
	rest, err := parseJobFlags(fs, args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	pid := 0
	if len(rest) == 2 && what != "ls" {
		if pid, err = strconv.Atoi(rest[1]); err != nil || pid < 1 {
			return 1, fmt.Errorf("bad job %q: want a number, as in sp jobs ls", rest[1])
		}
		rest = rest[:1]
	}
	if len(rest) != 1 || what == "kill" && pid == 0 {
		return 1, errors.New(jobsUsage)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return 1, err
	}
	ctx, cancel := execSignalContext()
	defer cancel()
	j := jobs{c: c, id: rest[0], again: newAsker(c)}
	code := 0
	switch what {
	case "ls":
		err = j.ls(ctx, *jsonOut)
	case "logs":
		err = j.logs(ctx, pid, *follow)
	case "wait":
		code, err = j.wait(ctx, pid)
	case "kill":
		_, err = c.KillProcess(ctx, j.id, pid)
	}
	if err != nil {
		if ctx.Err() != nil {
			return 130, nil
		}
		return 1, cliError(base, err)
	}
	return code, nil
}

// parseJobFlags parses flags that may stand between the arguments, and returns
// those.
func parseJobFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var rest []string
	for {
		if err := parseFlags(fs, args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return rest, nil
		}
		rest, args = append(rest, fs.Arg(0)), fs.Args()[1:]
	}
}

type jobs struct {
	c     *client.Client
	id    string
	again *asker // for what is asked more than once
}

func (j jobs) list(ctx context.Context) ([]proto.Process, error) {
	return ask(ctx, j.again, func(ctx context.Context, c *client.Client) ([]proto.Process, error) {
		return c.ListProcesses(ctx, j.id)
	})
}

// logPart is what ProcessLog returns.
type logPart struct {
	b    []byte
	next int64
	more bool
}

func (j jobs) log(ctx context.Context, pid int, offset int64) (logPart, error) {
	return ask(ctx, j.again, func(ctx context.Context, c *client.Client) (l logPart, err error) {
		l.b, l.next, l.more, err = c.ProcessLog(ctx, j.id, pid, offset)
		return l, err
	})
}

func (j jobs) ls(ctx context.Context, asJSON bool) error {
	list, err := j.list(ctx)
	if err != nil {
		return err
	}
	slices.SortFunc(list, func(a, b proto.Process) int { return a.StartedAt.Compare(b.StartedAt) })
	if asJSON {
		if list == nil {
			list = []proto.Process{}
		}
		return writeJSON(cliOut, list)
	}
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "JOB\tSTATE\tSTARTED\tCOMMAND")
	for _, p := range list {
		fmt.Fprintf(tw, "%d\t%s\t%s ago\t%s\n", p.PID, jobState(p), humanDuration(time.Since(p.StartedAt)), jobCommand(p))
	}
	return tw.Flush()
}

func jobState(p proto.Process) string {
	switch {
	case p.Running:
		return "running"
	case p.ExitCode < 0:
		return "killed"
	}
	return "exited " + strconv.Itoa(p.ExitCode)
}

func jobCommand(p proto.Process) string {
	cmd := p.Cmd
	if len(cmd) == 3 && cmd[0] == "/bin/sh" && cmd[1] == "-c" {
		cmd = cmd[2:] // --shell
	}
	s := []rune(sanitizeCell(strings.Join(cmd, " ")))
	if len(s) > 80 {
		s = append(s[:77], []rune("...")...)
	}
	return string(s)
}

// find returns the job pid, or with 0 the one that was started last.
func (j jobs) find(ctx context.Context, pid int) (proto.Process, error) {
	list, err := j.list(ctx)
	if err != nil {
		return proto.Process{}, err
	}
	var last proto.Process
	for _, p := range list {
		if p.PID == pid {
			return p, nil
		}
		if last.PID == 0 || p.StartedAt.After(last.StartedAt) {
			last = p
		}
	}
	if pid != 0 {
		return proto.Process{}, fmt.Errorf("sandbox %s has no job %d: see sp jobs ls %s", j.id, pid, j.id)
	}
	if last.PID == 0 {
		return proto.Process{}, fmt.Errorf("sandbox %s has no jobs: sp exec --background starts one", j.id)
	}
	return last, nil
}

func (j jobs) logs(ctx context.Context, pid int, follow bool) error {
	p, err := j.find(ctx, pid)
	if err != nil {
		return err
	}
	for offset := int64(0); ; {
		for more := true; more; {
			part, err := j.log(ctx, p.PID, offset)
			if err != nil {
				return logError(err)
			}
			if _, err := cliOut.Write(part.b); err != nil {
				return err
			}
			offset, more = part.next, part.more
		}
		// It had ended before the log was read: that was all of it.
		if !follow || !p.Running {
			return nil
		}
		if err := pause(ctx, jobsPoll); err != nil {
			return err
		}
		if p, err = j.find(ctx, p.PID); err != nil {
			return err
		}
	}
}

// logError says what to do about a sandbox whose agent can't give logs.
func logError(err error) error {
	var ae *client.APIError
	if errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound && strings.Contains(ae.Message, "page not found") {
		return errors.New("the image or the server of this sandbox is too old to give the logs of jobs: upgrade the server, install its images again and run sp rebuild")
	}
	return err
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// wait returns the exit code of the job pid once it ended; with 0 the first one
// that isn't 0 among the jobs that run now.
func (j jobs) wait(ctx context.Context, pid int) (int, error) {
	var pids []int
	if pid != 0 {
		pids = []int{pid}
	} else {
		list, err := j.list(ctx)
		if err != nil {
			return 1, err
		}
		for _, p := range list {
			if p.Running {
				pids = append(pids, p.PID)
			}
		}
	}
	first := 0
	for _, pid := range pids {
		p, err := j.find(ctx, pid)
		for err == nil && p.Running {
			if err = pause(ctx, jobsPoll); err == nil {
				p, err = j.find(ctx, pid)
			}
		}
		if err != nil {
			return 1, err
		}
		code := p.ExitCode
		if code < 0 {
			fmt.Fprintf(cliErr, "job %d was killed\n", pid)
			code = 137 // as a shell says it
		}
		first = cmp.Or(first, code)
	}
	return first, nil
}

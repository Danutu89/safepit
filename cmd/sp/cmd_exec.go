package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// execSignalContext is replaced in tests to cancel a running exec.
var execSignalContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

const execUsage = "usage: sp exec [flags] <id> <cmd...>, or: sp exec [flags] --shell 'string' <id>"

// cmdExec is `sp exec`. Its exit code is the command's, or one of exec_result.go.
func cmdExec(args []string) (int, error) {
	fs := cliFlagSet("exec")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	var envFlags cliKVFlag
	fs.Var(&envFlags, "e", "environment variable KEY=VALUE (repeatable)")
	cwd := fs.String("cwd", "", "working directory inside the sandbox")
	user := fs.String("user", "", "run as this user of the sandbox, in their home unless --cwd is given (default: root)")
	timeout := fs.Duration("timeout", 0, "command timeout, e.g. 30s or 5m (default: server's 10m)")
	stdinFlag := fs.Bool("i", false, "send piped stdin through the exec request (at most 1 MiB with the rest of the request)")
	var tty, both bool
	fs.BoolVar(&tty, "t", false, "run the command in a terminal, connected to this one")
	fs.BoolVar(&both, "it", false, "the same as -t")
	background := fs.Bool("background", false, "start the command, print its number and return: sp jobs shows, follows and ends it")
	shell := fs.String("shell", "", "run a shell command string with /bin/sh -c")
	jsonOut := fs.Bool("json", false, "print one JSON object when the command has ended, instead of its output: exit_code, stdout, stderr, duration_ms, timed_out, oom_killed, oom_kills, truncated, error")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp exec [flags] <id> <cmd...>")
		fmt.Fprintln(cliErr, "       sp exec [flags] --shell 'string' <id>")
		fmt.Fprintln(cliErr, "       sp exec -it [flags] <id> <cmd...>")
		fmt.Fprintln(cliErr, "       sp exec --background [flags] <id> <cmd...>")
		fmt.Fprintln(cliErr, "Runs a command in a sandbox and prints its output as it comes. The flags go before the")
		fmt.Fprintln(cliErr, "id: all that follows it is the command (a -- in between is fine).")
		fmt.Fprintln(cliErr, "Exits with the command's exit code, or 124: timed out, 125: sp itself had trouble,")
		fmt.Fprintln(cliErr, "126: the command can't be run, 127: it isn't there, 130: Ctrl-C, 128+N: signal N.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		if err != nil {
			return exitTrouble, err
		}
		return 0, nil
	}
	code, err := runExec(fs, args, execFlags{
		url: *urlFlag, env: envFlags, cwd: *cwd, user: *user, timeout: *timeout, stdin: *stdinFlag,
		tty: tty || both, background: *background, shell: *shell, json: *jsonOut,
	})
	if err != nil && *jsonOut {
		// The caller parses stdout whatever happened.
		if werr := writeJSON(cliOut, execJSON{ExitCode: code, Error: sanitizeError(err).Error()}); werr != nil {
			return exitTrouble, fmt.Errorf("cannot write the result: %w", werr)
		}
	}
	return code, err
}

type execFlags struct {
	url, cwd, user, shell        string
	env                          []string
	timeout                      time.Duration
	stdin, tty, background, json bool
}

// execTarget splits what follows the flags of `sp exec` into the sandbox and
// the command.
func execTarget(fs *flag.FlagSet, args []string) (id string, cmd []string, err error) {
	rest := fs.Args()
	if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
		return "", nil, errors.New("the sandbox id goes before the --: sp exec [flags] <id> -- <cmd...>")
	}
	if len(rest) == 0 {
		return "", nil, errors.New(execUsage)
	}
	id, cmd = rest[0], rest[1:]
	if len(cmd) > 0 && cmd[0] == "--" {
		cmd = cmd[1:]
	}
	return id, cmd, nil
}

func runExec(fs *flag.FlagSet, args []string, f execFlags) (int, error) {
	id, cmdArgs, err := execTarget(fs, args)
	if err != nil {
		return exitTrouble, err
	}
	req := proto.ExecRequest{User: f.user}
	switch {
	case f.shell != "" && len(cmdArgs) > 0:
		return exitTrouble, errors.New("use either --shell or <cmd...> after the id, not both")
	case f.shell != "":
		req.Shell = f.shell
	case len(cmdArgs) > 0:
		req.Cmd = cmdArgs
	default:
		return exitTrouble, errors.New(execUsage)
	}
	if f.cwd != "" {
		req.Cwd = f.cwd
	}
	if f.timeout < 0 {
		return exitTrouble, errors.New("--timeout must not be negative")
	}
	if f.timeout > 0 {
		ms := f.timeout / time.Millisecond
		if ms < 1 {
			ms = 1
		}
		req.TimeoutMs = int(ms)
	}
	env, err := cliParseKV(f.env, "-e")
	if err != nil {
		return exitTrouble, err
	}
	if len(env) > 0 {
		req.Env = env
	}
	if f.background && (f.tty || f.timeout > 0) {
		return exitTrouble, errors.New("--background goes with neither a terminal nor --timeout")
	}
	if f.json && (f.tty || f.background) {
		return exitTrouble, errors.New("--json goes with neither a terminal nor --background")
	}
	if f.tty {
		if f.timeout > 0 {
			return exitTrouble, errors.New("--timeout does not apply to a terminal: leave out one of -t and --timeout")
		}
		return execTerminal(f.url, id, proto.PTYStartRequest{Cmd: req.Cmd, Shell: req.Shell, Cwd: req.Cwd, Env: req.Env, User: req.User})
	}
	if f.stdin {
		data, err := io.ReadAll(io.LimitReader(cliIn, client.MaxExecRequestBytes+1))
		if err != nil {
			return exitTrouble, err
		}
		if len(data) > client.MaxExecRequestBytes {
			return exitTrouble, fmt.Errorf("exec stdin is too large: more than the server limit of 1 MiB (%d bytes) total for cmd, env and stdin", client.MaxExecRequestBytes)
		}
		if !utf8.Valid(data) {
			return exitTrouble, errors.New("stdin is not valid UTF-8: the exec API carries stdin as a JSON string, so binary input is not supported")
		}
		req.Stdin = string(data)
	}
	base, c, err := cliConnect(f.url)
	if err != nil {
		return exitTrouble, err
	}
	ctx, cancel := execSignalContext()
	defer cancel()
	if f.background {
		return startJob(ctx, base, c, id, req)
	}
	if f.json {
		return execToJSON(ctx, base, c, id, req)
	}
	var why string // what the guest said about a command without an exit code
	var oomKilled bool
	var writeErr error
	write := func(w io.Writer, s string) {
		if _, err := io.WriteString(w, s); err != nil && writeErr == nil {
			// Nobody gets the output any more: stop the command too.
			writeErr = err
			cancel()
		}
	}
	blocked := blockedAfterExec(c, id) // cmd_access.go
	code, err := c.ExecStream(ctx, id, req, func(ev proto.ExecEvent) {
		switch ev.Type {
		case "stdout":
			write(cliOut, ev.Data)
		case "stderr", "error":
			if ev.Type == "error" {
				why = strings.TrimSuffix(ev.Data, "\n")
				if ev.Data != "" && !endsWithNewline(ev.Data) {
					ev.Data += "\n"
				}
			}
			write(cliErr, ev.Data)
		case "exit":
			if ev.OOMKilled {
				oomKilled = true
				write(cliErr, "sp: the sandbox ran out of memory and the command was killed\n")
			} else if ev.OOMKills > 0 {
				write(cliErr, fmt.Sprintf("sp: the sandbox ran out of memory while the command ran: %d killed, of it or of another one\n", ev.OOMKills))
			}
		}
	})
	if writeErr != nil {
		return exitTrouble, fmt.Errorf("cannot write the command's output: %w", writeErr)
	}
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return exitInterrupted, nil
		}
		return exitTrouble, cliError(base, err)
	}
	exit := execExit(code, false, oomKilled, why)
	if code < 0 && why == "" && !oomKilled {
		fmt.Fprintln(cliErr, "sp: command failed to start or timed out")
	}
	sayExecHint(exit, code, id, req)
	if startExit(why) == 0 { // else nothing ran
		blocked(exit)
	}
	return exit, nil
}

// sayExecHint tells what to do about a command that sp exits with exit for,
// when it had no exit code itself.
func sayExecHint(exit, code int, id string, req proto.ExecRequest) {
	switch {
	case code >= 0:
	case exit == exitTimedOut:
		fmt.Fprintln(cliErr, "sp: the command was stopped; --timeout gives it longer, --background lets it go on by itself (see sp jobs)")
	case exit == exitNotFound || exit == exitCannotRun:
		if hint := execHint(id, req); hint != "" {
			fmt.Fprintln(cliErr, "sp:", sanitizeCell(hint))
		}
	}
}

// execToJSON is `sp exec --json`. The server caps the output, so that the
// answer has a limit too.
func execToJSON(ctx context.Context, base string, c *client.Client, id string, req proto.ExecRequest) (int, error) {
	blocked := blockedAfterExec(c, id)
	res, err := c.Exec(ctx, id, req)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return exitInterrupted, errors.New("interrupted")
		}
		return startErrorExit(err), cliError(base, err)
	}
	exit := execExit(res.ExitCode, res.TimedOut, res.OOMKilled, res.Error)
	if err := writeJSON(cliOut, execJSON{
		ExitCode: exit, Stdout: res.Stdout, Stderr: res.Stderr, DurationMs: res.DurationMs,
		TimedOut: res.TimedOut, OOMKilled: res.OOMKilled, OOMKills: res.OOMKills, Truncated: res.Truncated, Error: res.Error,
	}); err != nil {
		return exitTrouble, fmt.Errorf("cannot write the result: %w", err)
	}
	sayExecHint(exit, res.ExitCode, id, req)
	if startExit(res.Error) == 0 {
		blocked(exit)
	}
	return exit, nil
}

func endsWithNewline(s string) bool {
	return len(s) > 0 && s[len(s)-1] == '\n'
}

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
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

func cmdExec(args []string) (int, error) {
	// Split at the first bare "--": everything before it is flags and the
	// sandbox id, everything after it is the command's argv.
	var pre, cmdArgs []string
	for i, a := range args {
		if a == "--" {
			pre, cmdArgs = args[:i], args[i+1:]
			break
		}
	}
	if pre == nil {
		pre = args
	}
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
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp exec [flags] <id> -- <cmd...>")
		fmt.Fprintln(cliErr, "       sp exec [flags] --shell 'string' <id>")
		fmt.Fprintln(cliErr, "       sp exec -it [flags] <id> -- <cmd...>")
		fmt.Fprintln(cliErr, "       sp exec --background [flags] <id> -- <cmd...>")
		fmt.Fprintln(cliErr, "Streams stdout/stderr over SSE and exits with the command's exit code.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, pre); done || err != nil {
		if err != nil {
			return 1, err
		}
		return 0, nil
	}
	if fs.NArg() != 1 {
		return 1, errors.New("usage: sp exec [flags] <id> -- <cmd...>")
	}
	id := fs.Arg(0)
	req := proto.ExecRequest{User: *user}
	switch {
	case *shell != "" && len(cmdArgs) > 0:
		return 1, errors.New("use either --shell or -- <cmd...>, not both")
	case *shell != "":
		req.Shell = *shell
	case len(cmdArgs) > 0:
		req.Cmd = cmdArgs
	default:
		return 1, errors.New("usage: sp exec [flags] <id> -- <cmd...>")
	}
	if *cwd != "" {
		req.Cwd = *cwd
	}
	if *timeout < 0 {
		return 1, errors.New("--timeout must not be negative")
	}
	if *timeout > 0 {
		ms := *timeout / time.Millisecond
		if ms < 1 {
			ms = 1
		}
		req.TimeoutMs = int(ms)
	}
	env, err := cliParseKV(envFlags, "-e")
	if err != nil {
		return 1, err
	}
	if len(env) > 0 {
		req.Env = env
	}
	if *background && (tty || both || *timeout > 0) {
		return 1, errors.New("--background goes with neither a terminal nor --timeout")
	}
	if tty || both {
		if *timeout > 0 {
			return 1, errors.New("--timeout does not apply to a terminal: leave out one of -t and --timeout")
		}
		return execTerminal(*urlFlag, id, proto.PTYStartRequest{Cmd: req.Cmd, Shell: req.Shell, Cwd: req.Cwd, Env: req.Env, User: req.User})
	}
	if *stdinFlag {
		data, err := io.ReadAll(io.LimitReader(cliIn, client.MaxExecRequestBytes+1))
		if err != nil {
			return 1, err
		}
		if len(data) > client.MaxExecRequestBytes {
			return 1, fmt.Errorf("exec stdin is too large: more than the server limit of 1 MiB (%d bytes) total for cmd, env and stdin", client.MaxExecRequestBytes)
		}
		if !utf8.Valid(data) {
			return 1, errors.New("stdin is not valid UTF-8: the exec API carries stdin as a JSON string, so binary input is not supported")
		}
		req.Stdin = string(data)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return 1, err
	}
	ctx, cancel := execSignalContext()
	defer cancel()
	if *background {
		return startJob(ctx, base, c, id, req)
	}
	errorShown := false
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
				errorShown = true
				if ev.Data != "" && !endsWithNewline(ev.Data) {
					ev.Data += "\n"
				}
			}
			write(cliErr, ev.Data)
		case "exit":
			if ev.OOMKilled {
				errorShown = true
				write(cliErr, "sp: the sandbox ran out of memory and the command was killed\n")
			}
		}
	})
	if writeErr != nil {
		return 1, fmt.Errorf("cannot write the command's output: %w", writeErr)
	}
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return 130, nil
		}
		return 1, cliError(base, err)
	}
	blocked(code)
	if code < 0 {
		if !errorShown {
			fmt.Fprintln(cliErr, "sp: command failed to start or timed out")
		}
		return 1, nil
	}
	return code, nil
}

func endsWithNewline(s string) bool {
	return len(s) > 0 && s[len(s)-1] == '\n'
}

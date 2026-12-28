package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// cmdShell is `sp shell`: a login shell in a terminal.
func cmdShell(args []string) (int, error) {
	fs := cliFlagSet("shell")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	var envFlags cliKVFlag
	fs.Var(&envFlags, "e", "environment variable KEY=VALUE (repeatable)")
	cwd := fs.String("cwd", "", "working directory inside the sandbox")
	user := fs.String("user", "", "open the shell of this user of the sandbox, in their home unless --cwd is given (default: root)")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp shell [flags] <id>")
		fmt.Fprintln(cliErr, "Opens a shell in the sandbox, which resumes first if it was paused for being idle.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		if err != nil {
			return 1, err
		}
		return 0, nil
	}
	if fs.NArg() != 1 {
		return 1, errors.New("usage: sp shell [flags] <id>")
	}
	env, err := cliParseKV(envFlags, "-e")
	if err != nil {
		return 1, err
	}
	return execTerminal(*urlFlag, fs.Arg(0), proto.PTYStartRequest{Cwd: *cwd, Env: env, User: *user})
}

// execTerminal is also `sp exec -t`, whose exit codes it returns.
func execTerminal(urlFlag, id string, req proto.PTYStartRequest) (int, error) {
	in, err := terminalIn()
	if err != nil {
		return exitTrouble, err
	}
	base, c, err := cliConnect(urlFlag)
	if err != nil {
		return exitTrouble, err
	}
	code, err := runTerminal(context.Background(), c, in, id, req)
	if err != nil {
		return startErrorExit(err), cliError(base, err)
	}
	return code, nil
}

// terminalIn is the terminal the user types in.
func terminalIn() (*os.File, error) {
	in, ok := cliIn.(*os.File)
	if !ok || !isTerminal(in.Fd()) {
		return nil, errors.New("this needs a terminal, and the input is not one; without one use: sp exec <id> -- <cmd...>")
	}
	return in, nil
}

// runTerminal connects the user's terminal to a command in the sandbox. The
// terminal is as it was when it returns, whatever ended it.
func runTerminal(ctx context.Context, c *client.Client, in *os.File, id string, req proto.PTYStartRequest) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req.Rows, req.Cols = terminalSize(in)
	if t := os.Getenv("TERM"); t != "" && t != "dumb" && !strings.ContainsFunc(t, func(r rune) bool { return r <= ' ' || r > '~' }) {
		req.Term = t
	}
	// Both before raw mode: a signal in between would leave the terminal in it.
	ended := make(chan os.Signal, 1)
	notifyEnd(ended)
	defer signal.Stop(ended)
	resized := make(chan os.Signal, 1)
	notifyResize(resized)
	defer signal.Stop(resized)

	type opened struct {
		p   *client.PTY
		err error
	}
	ch := make(chan opened, 1)
	go func() {
		p, err := c.OpenPTY(ctx, id, req)
		ch <- opened{p, err}
	}()
	var p *client.PTY
	select {
	case o := <-ch:
		if o.err != nil {
			return 1, o.err
		}
		p = o.p
	case <-ended:
		return 130, nil // cancel ends the command, should it have started
	}
	defer p.Close()
	restore, err := makeRaw(in)
	if err != nil {
		return 1, err
	}
	defer restore()

	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				if _, err := p.Write(buf[:n]); err != nil {
					return
				}
			}
			if err != nil {
				p.Close() // the terminal is gone
				return
			}
		}
	}()
	stop := make(chan struct{})
	defer close(stop)
	interrupted := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-resized:
				if rows, cols := terminalSize(in); rows > 0 && cols > 0 {
					_ = p.Resize(rows, cols)
				}
			case <-ended:
				close(interrupted)
				p.Close()
				return
			}
		}
	}()
	code, err := p.Run(func(b []byte) error { _, err := cliOut.Write(b); return err })
	select {
	case <-interrupted:
		return 130, nil
	default:
	}
	if err != nil {
		return 1, err
	}
	return code, nil
}

package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

const agentUsage = "usage: sp agent login <agent> [--setup-token | --port-forward] | ls [--json] | logout <agent> [--force]"

// agentLogin is how the official client of each agent logs in without a
// browser of its own.
var agentLogin = map[string][]string{
	"agy":      {"agy", "login", "--no-browser"},
	"claude":   {"claude", "auth", "login"},
	"codex":    {"codex", "login", "--device-auth"},
	"opencode": {"opencode", "auth", "login", "-p", "github-copilot"},
}

const agentLoginNote = `You log in with %s's own client, in a sandbox made for this, on your own account
and under its vendor's terms: keep it for your own use. The gateway stores the
session encrypted. What runs in a sandbox started with --agent-auth %s can use
that session, and read it.

`

// cmdAgent manages the subscription logins of the coding agents.
func cmdAgent(args []string) error {
	if len(args) == 0 {
		return errors.New(agentUsage)
	}
	switch args[0] {
	case "login":
		return cmdAgentLogin(args[1:])
	case "ls":
		return cmdAgentList(args[1:])
	case "logout":
		return cmdAgentLogout(args[1:])
	case "help", "-h", "--help":
		fmt.Fprintln(cliErr, agentUsage)
		return nil
	default:
		return fmt.Errorf("unknown agent command %q (want login, ls or logout)", args[0])
	}
}

func agentNames() string { return strings.Join(authbundle.Names(), ", ") }

func cmdAgentLogin(args []string) error {
	const usage = "usage: sp agent login <agent> [--setup-token | --port-forward] [--url URL]"
	fs := cliFlagSet("agent login")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	setupToken := fs.Bool("setup-token", false, "claude: read what `claude setup-token` printed on your machine, instead of logging in")
	forward := fs.Bool("port-forward", false, "codex: log in with the browser of this machine, through "+codexCallback+", instead of a device code")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, usage)
		fmt.Fprintln(cliErr, "Logs in to a coding agent with a subscription: "+agentNames()+".")
		fmt.Fprintln(cliErr, "Then: sp create --agent-auth <agent>")
		cliPrintDefaults(fs)
	}
	agent, done, err := parseAgent(fs.Name(), usage, func() (string, error) { return parseOneArg(fs, args) })
	if done || err != nil {
		return err
	}
	if *setupToken && agent != "claude" {
		return errors.New("--setup-token is only for claude")
	}
	if *forward && agent != "codex" {
		return errors.New("--port-forward is only for codex")
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	if *setupToken {
		token, err := readSecretLine("Setup token: ")
		if err != nil {
			return err
		}
		if token == "" {
			return errors.New("no setup token given; run `claude setup-token` on your machine and paste what it prints")
		}
		if err := c.SetAgentToken(context.Background(), agent, token); err != nil {
			return cliError(base, err)
		}
	} else {
		in, err := terminalIn()
		if err != nil {
			return errors.New("sp agent login needs a terminal, and the input is not one")
		}
		if err := loginInSandbox(c, in, agent, *forward); err != nil {
			return cliError(base, err)
		}
	}
	_, err = fmt.Fprintf(cliOut, "logged in to %s; start it with: sp create --agent-auth %s\n", agent, agent)
	return err
}

// parseAgent returns the agent named by the one argument of a command.
func parseAgent(name, usage string, parse func() (string, error)) (agent string, done bool, err error) {
	agent, err = parse()
	switch {
	case errors.Is(err, flag.ErrHelp):
		return "", true, nil
	case err != nil:
		return "", false, err
	case agent == "":
		return "", false, errors.New(usage)
	}
	if err := authbundle.CheckNames([]string{agent}); err != nil {
		return "", false, fmt.Errorf("%s: %w", name, err)
	}
	return agent, false, nil
}

// loginInSandbox runs the login of agent in a sandbox of its own, which is
// deleted whatever happens, and has the gateway keep the session.
func loginInSandbox(c *client.Client, in *os.File, agent string, forward bool) (err error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan os.Signal, 1)
	notifyEnd(ended)
	defer signal.Stop(ended)
	go func() {
		select {
		case <-ended:
			cancel()
		case <-ctx.Done():
		}
	}()

	fmt.Fprintf(cliErr, agentLoginNote, agent, agent)
	cmd := agentLogin[agent]
	var l net.Listener
	if forward {
		cmd = []string{"codex", "login"}
		if l, err = net.Listen("tcp", codexCallback); err != nil {
			return fmt.Errorf("--port-forward: %w; stop what uses the port, or log in without the flag", err)
		}
		defer l.Close()
	}
	sb, err := c.StartAgentLogin(ctx, agent)
	if err != nil {
		if ctx.Err() != nil {
			return errLoginStopped
		}
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if derr := c.DeleteSandbox(ctx, sb.ID); derr != nil {
			fmt.Fprintf(cliErr, "the login sandbox was not deleted (it expires within 10 minutes); run: sp rm %s\n", sanitizeCell(sb.ID))
		}
	}()
	if forward {
		srv := &http.Server{Handler: callbackHandler(c, sb.ID), ReadHeaderTimeout: 10 * time.Second}
		go srv.Serve(l)
		defer func() {
			// The browser may still be loading the last page.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
		}()
	}
	code, err := runTerminal(ctx, c, in, sb.ID, proto.PTYStartRequest{Cmd: cmd})
	switch {
	case ctx.Err() != nil || code == 130:
		return errLoginStopped
	case err != nil:
		return err
	case code != 0:
		return fmt.Errorf("%s ended with exit code %d; nothing was saved", strings.Join(cmd, " "), code)
	}
	return c.CommitAgentLogin(ctx, agent, sb.ID)
}

var errLoginStopped = errors.New("the login was stopped; nothing was saved")

// codexCallback is where the browser returns to after a login to codex: the
// vendor accepts no other address.
const codexCallback = "127.0.0.1:1455"

// callbackHandler gives the browser's return from the vendor to the codex that
// waits for it in the sandbox, and nothing else. It goes as a command because
// a preview needs the gateway to have a wildcard domain.
func callbackHandler(c *client.Client, id string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Another site must not reach it under a name that points here.
		if r.Host != "localhost:1455" && r.Host != codexCallback {
			http.Error(w, "unknown host", http.StatusForbidden)
			return
		}
		target := r.URL.RequestURI()
		if r.Method != http.MethodGet || r.URL.Path != "/auth/callback" && r.URL.Path != "/success" ||
			strings.ContainsFunc(target, func(c rune) bool { return c <= ' ' || c > '~' || c == '"' || c == '\\' }) {
			http.NotFound(w, r)
			return
		}
		// The code of the login is in the URL: on stdin no process list has it.
		res, err := c.Exec(r.Context(), id, proto.ExecRequest{
			Cmd:       []string{"curl", "-q", "-sS", "-i", "--http1.1", "--noproxy", "*", "--max-time", "30", "--config", "-"},
			Stdin:     fmt.Sprintf("url = \"http://%s%s\"\n", codexCallback, target),
			TimeoutMs: 40_000,
		})
		if err != nil || res.ExitCode != 0 {
			http.Error(w, "codex did not answer in the sandbox; go back to the terminal and try again", http.StatusBadGateway)
			return
		}
		resp, err := http.ReadResponse(bufio.NewReader(strings.NewReader(res.Stdout)), r)
		if err != nil {
			http.Error(w, "codex gave an answer that can't be read", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for _, h := range []string{"Content-Type", "Location"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
}

func cmdAgentList(args []string) error {
	const usage = "usage: sp agent ls [--json] [--url URL]"
	fs := cliFlagSet("agent ls")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	jsonOut := fs.Bool("json", false, "print them as JSON")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, usage)
		fmt.Fprintln(cliErr, "Lists the coding agents you are logged in to, and the sandboxes that have each login,")
		fmt.Fprintln(cliErr, "then the accounts that whoever runs the server set up for you.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(usage)
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	accounts, err := c.ListAgentAccounts(context.Background())
	if err != nil {
		return cliError(base, err)
	}
	list, err := c.ListAuthProfiles(context.Background())
	if e := (*client.APIError)(nil); errors.As(err, &e) && e.StatusCode == http.StatusForbidden && len(accounts) > 0 {
		err = nil // a key with limits has no logins
	}
	if err != nil {
		return cliError(base, err)
	}
	if *jsonOut {
		out := make([]any, 0, len(list)+len(accounts))
		for _, p := range list {
			out = append(out, p)
		}
		for _, a := range accounts {
			out = append(out, accountRow{Agent: a.Agent, Account: a.Name, Default: a.Default, ExpiresAt: a.ExpiresAt, UpdatedAt: a.UpdatedAt})
		}
		return writeJSON(cliOut, out)
	}
	now := time.Now()
	tw := tabwriter.NewWriter(cliOut, 0, 0, 2, ' ', 0)
	if len(list) > 0 || len(accounts) == 0 {
		fmt.Fprintln(tw, "AGENT\tLOGGED IN\tRENEWED\tSANDBOXES")
	}
	for _, p := range list {
		in := "-"
		if len(p.Sandboxes) > 0 {
			in = strings.Join(p.Sandboxes, ",")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", sanitizeCell(p.Agent), humanDuration(now.Sub(p.CreatedAt)), humanDuration(now.Sub(p.UpdatedAt)), sanitizeCell(in))
	}
	if err := tw.Flush(); err != nil || len(accounts) == 0 {
		return err
	}
	if len(list) > 0 {
		fmt.Fprintln(cliOut)
	}
	fmt.Fprintln(tw, "AGENT\tACCOUNT\tDEFAULT\tEXPIRES")
	for _, a := range accounts {
		def, ends := "-", "-"
		if a.Default {
			def = "yes"
		}
		if a.ExpiresAt != nil {
			ends = humanUntil(a.ExpiresAt.Sub(now))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", sanitizeCell(a.Agent), sanitizeCell(a.Name), def, ends)
	}
	return tw.Flush()
}

// accountRow is an agent account in `sp agent ls --json`, beside the logins:
// only accounts have an "account".
type accountRow struct {
	Agent     string     `json:"agent"`
	Account   string     `json:"account"`
	Default   bool       `json:"default"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
}

func cmdAgentLogout(args []string) error {
	const usage = "usage: sp agent logout <agent> [--force] [--url URL]"
	fs := cliFlagSet("agent logout")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	force := fs.Bool("force", false, "also when a sandbox is using a login that works in one at a time (codex)")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, usage)
		fmt.Fprintln(cliErr, "Deletes the login from the gateway and from the sandboxes that have it. To end the")
		fmt.Fprintln(cliErr, "session at the vendor too, use the settings of your account there.")
		cliPrintDefaults(fs)
	}
	agent, done, err := parseAgent(fs.Name(), usage, func() (string, error) { return parseOneArg(fs, args) })
	if done || err != nil {
		return err
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	out, err := c.DeleteAgentLogin(context.Background(), agent, *force)
	if err != nil {
		return cliError(base, err)
	}
	fmt.Fprintf(cliOut, "logged out of %s\n", agent)
	if len(out.Failed) > 0 {
		ids := sanitizeCell(strings.Join(out.Failed, " "))
		return fmt.Errorf("these sandboxes may still have the session: %s; delete them with: sp rm %s", ids, ids)
	}
	return nil
}

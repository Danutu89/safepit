package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

// connectRead prints what `sp connect` needs from a server that selfhost.sh
// installed. It runs as root there. The marks tell its lines from what the
// login files of the user print.
const connectRead = `cd /etc/safepit 2>/dev/null && [ -s api-key ] && [ -f server.env ] || { echo safepit:missing; exit 0; }
sed -n "1s/^/safepit:key=/p" api-key
sed -n "s/^SAFEPIT_LISTEN=/safepit:listen=/p; s/^SAFEPIT_PUBLIC_URL=/safepit:url=/p" server.env`

// connectScript runs connectRead as root, or says that sudo wants a password.
var connectScript = `if [ "$(id -u)" = 0 ]; then sh -c ` + shellQuote(connectRead) + `
elif ! command -v sudo >/dev/null 2>&1; then echo safepit:nosudo
elif sudo -n true 2>/dev/null; then sudo -n sh -c ` + shellQuote(connectRead) + `
else echo safepit:password; fi`

// connectSudo is connectRead with sudo's password on stdin.
var connectSudo = "sudo -S sh -c " + shellQuote(connectRead)

func cmdConnect(args []string) error {
	fs := cliFlagSet("connect")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp connect <user@server>")
		fmt.Fprintln(cliErr, "Links this computer to a server that selfhost.sh installed, over SSH as you reach")
		fmt.Fprintln(cliErr, "it already: saves its address and API key, and sets up `ssh <id>.safepit`.")
		cliPrintDefaults(fs)
	}
	dest, err := parseOneArg(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if dest == "" {
		return errors.New("usage: sp connect <user@server>")
	}
	if err := checkSSHDest(dest); err != nil {
		return err
	}
	got, err := readServer(dest)
	if err != nil {
		return err
	}
	cfg, err := chooseRoute(dest, got)
	if err != nil {
		return err
	}
	path, err := cliSaveConfig(cfg)
	if err != nil {
		return err
	}
	how := cfg.URL
	if cfg.SSH != "" {
		how = "through SSH"
	}
	fmt.Fprintf(cliOut, "connected to %s, %s (saved to %s)\n", dest, how, path)
	block, err := makeSSHBlock()
	if err != nil {
		return err
	}
	if err := installSSHConfig("", block); err != nil {
		return err
	}
	if cfg.SSH != "" && !sshWithoutAsking(dest) {
		fmt.Fprintf(cliErr, "sp: warning: ssh %s asks for a password each time, and an editor cannot answer. Give the server your key once: ssh-copy-id %s\n", dest, shellQuote(dest))
	}
	for _, name := range []string{"SAFEPIT_URL", "SAFEPIT_API_KEY"} {
		if os.Getenv(name) != "" {
			fmt.Fprintf(cliErr, "sp: warning: %s is set in this shell and wins over what was saved\n", name)
		}
	}
	fmt.Fprintln(cliOut, "Next, a sandbox for Claude Code, Codex and your editor:  sp code")
	return nil
}

// serverInfo is what connectRead prints.
type serverInfo struct{ key, listen, url string }

// readServer asks the server, with the user's own ssh. ssh and sudo ask on the
// terminal for what they need.
func readServer(dest string) (serverInfo, error) {
	out, err := runSSH(dest, connectScript, nil)
	if err != nil {
		return serverInfo{}, err
	}
	got, state := parseServer(out)
	if state == "password" {
		pw, err := askSudoPassword(dest)
		if err != nil {
			return serverInfo{}, err
		}
		if out, err = runSSH(dest, connectSudo, strings.NewReader(pw+"\n")); err != nil {
			return serverInfo{}, err
		}
		got, state = parseServer(out)
	}
	switch {
	case state == "nosudo":
		return serverInfo{}, fmt.Errorf("the API key on %s is root's, and there is no sudo: use root@…", dest)
	case state == "missing":
		return serverInfo{}, fmt.Errorf("%s has no server installed by selfhost.sh (no /etc/safepit/api-key). Install one there first, or use `sp login --url URL` for another kind of server", dest)
	case got.key == "":
		return serverInfo{}, fmt.Errorf("%s didn't answer with an API key", dest)
	}
	return got, nil
}

// runSSH runs script on the server and returns its stdout.
func runSSH(dest, script string, stdin io.Reader) (string, error) {
	// sh, whatever the login shell is.
	cmd := exec.Command("ssh", sshArgs(dest, nil, "sh -c "+shellQuote(script))...)
	var out bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &out, cliErr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit) && exit.ExitCode() == 255:
		return "", fmt.Errorf("ssh %s doesn't work (see above); use the same user@server as when you log in to it", dest)
	case errors.As(err, &exit):
		return "", fmt.Errorf("reading the API key on %s failed (see above)", dest)
	case err != nil && !errors.Is(err, exec.ErrWaitDelay):
		return "", fmt.Errorf("ssh: %w", err)
	}
	return out.String(), nil
}

// parseServer reads the marked lines. state is a word instead of an answer.
func parseServer(out string) (got serverInfo, state string) {
	for line := range strings.Lines(out) {
		line, ok := strings.CutPrefix(strings.TrimSpace(line), "safepit:")
		if !ok {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			state = name
			continue
		}
		value = strings.Trim(value, `"'`) // as systemd reads them
		switch name {
		case "key":
			got.key = value
		case "listen":
			got.listen = value
		case "url":
			got.url = value
		}
	}
	return got, state
}

// askSudoPassword is a variable for the tests.
var askSudoPassword = func(dest string) (string, error) {
	in, ok := cliIn.(*os.File)
	if !ok || !isTerminal(in.Fd()) {
		return "", fmt.Errorf("sudo on %s wants a password, and there is no terminal to ask for it", dest)
	}
	return readPasswordNoEcho(in, cliErr, "sudo password on "+dest+" (sent over SSH, not saved): ")
}

// chooseRoute returns what to save: the address of the server in the tailnet or
// on https when it answers from here, otherwise its loopback through SSH.
func chooseRoute(dest string, got serverInfo) (cliConfig, error) {
	if directURL(got.url) {
		err := checkServer(cliConfig{URL: got.url, APIKey: got.key}, 10*time.Second)
		if err == nil {
			return cliConfig{URL: got.url, APIKey: got.key}, nil
		}
		fmt.Fprintf(cliErr, "sp: %v; using SSH instead. To use that address (is Tailscale on here?), run this again later\n", err)
	}
	host, port, err := net.SplitHostPort(got.listen)
	if err != nil {
		return cliConfig{}, fmt.Errorf("the server's SAFEPIT_LISTEN is not an address: %q", got.listen)
	}
	switch host {
	case "", "0.0.0.0", "::", "127.0.0.1":
		host = "localhost" // also the name in the links of previews
	}
	cfg := cliConfig{URL: "http://" + net.JoinHostPort(host, port), APIKey: got.key, SSH: dest}
	return cfg, checkServer(cfg, time.Minute)
}

// directURL reports whether the key may go to the server's public URL without
// SSH: over https, or in a tailnet, which encrypts by itself.
func directURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return strings.HasSuffix(u.Hostname(), ".ts.net") || err == nil && netip.MustParsePrefix("100.64.0.0/10").Contains(ip)
}

func checkServer(cfg cliConfig, wait time.Duration) error {
	c, err := cliNewSSHClient(cfg.URL, cfg.APIKey, cfg.SSH)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_, err = c.ListSandboxes(ctx)
	return cliError(cfg.URL, err)
}

// sshWithoutAsking reports whether ssh gets in with a key or an agent alone.
func sshWithoutAsking(dest string) bool {
	return exec.Command("ssh", sshArgs(dest, []string{"-o", "BatchMode=yes"}, "true")...).Run() == nil
}

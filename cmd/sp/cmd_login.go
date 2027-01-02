package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

const loginUsage = "usage: sp login [--no-browser | --paste] [--keep] [--url URL]"

func cmdLogin(args []string) error {
	fs := cliFlagSet("login")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	noBrowser := fs.Bool("no-browser", false, "only print the address to log in at, for a machine without a browser or without a terminal")
	paste := fs.Bool("paste", false, "ask for an API key, also when the server has a page to log in at")
	keep := fs.Bool("keep", false, "when this computer is logged in to another server, leave that as it is and do nothing")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, loginUsage)
		fmt.Fprintln(cliErr, "Opens the page where you log in, if the server has one. Otherwise, or with --paste,")
		fmt.Fprintln(cliErr, "asks for an API key. A key can also come from piped stdin. It is checked, then")
		fmt.Fprintln(cliErr, "saved to <config dir>/safepit/config.json (0600).")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(loginUsage)
	}
	if *paste && *noBrowser {
		return errors.New("--paste and --no-browser can't be used together")
	}
	base, _, _, err := cliResolveURL(*urlFlag)
	if err != nil {
		return err
	}
	if *keep {
		saved, _, err := cliLoadConfig()
		if err != nil {
			return err
		}
		if saved.APIKey != "" && (saved.URL != base || saved.SSH != "") {
			fmt.Fprintf(cliErr, "kept the login to %s. To use %s instead: sp login --url %s\n", sanitizeCell(saved.URL), base, base)
			return nil
		}
	}
	// The server that is saved is reached as always.
	dest := ""
	if *urlFlag == "" && os.Getenv("SAFEPIT_URL") == "" {
		if dest, err = cliResolveSSH(""); err != nil {
			return err
		}
	}
	f, ok := cliIn.(*os.File)
	terminal := ok && isTerminal(f.Fd())
	issuer, key := "", ""
	if !*paste && (terminal || *noBrowser) {
		if issuer, err = findLogin(base, dest); err != nil {
			return cliError(base, err)
		}
	}
	switch {
	case issuer != "":
		open := openBrowser
		if *noBrowser {
			open = nil
		}
		key, err = newDeviceLogin(issuer, open).run(context.Background())
		err = sanitizeError(err)
	case *noBrowser && !terminal:
		err = fmt.Errorf("%s has no page to log in at: pipe an API key to sp login", base)
	default:
		key, err = readAPIKey()
	}
	if err != nil {
		return err
	}
	if key == "" {
		return errors.New("no API key given")
	}
	c, err := cliNewSSHClient(base, key, dest)
	if err != nil {
		return err
	}
	c = c.WithUserAgent("sp/" + version + proto.LoginMark)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner := ""
	if issuer != "" {
		me, err := c.Me(ctx)
		if err != nil {
			return cliError(base, err)
		}
		owner = " as " + sanitizeCell(me.OwnerID)
	} else if _, err := c.ListSandboxes(ctx); err != nil {
		return cliError(base, err)
	}
	path, err := cliSaveConfig(cliConfig{URL: base, APIKey: key, SSH: dest})
	if err != nil {
		return err
	}
	fmt.Fprintf(cliOut, "logged in to %s%s (saved to %s)\n", base, owner, path)
	return nil
}

// findLogin returns where the server says that people log in, or "". It sends
// no key.
func findLogin(base, dest string) (string, error) {
	c, err := cliNewSSHClient(base, "", dest)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d, err := c.Discover(ctx)
	if ue := (*url.Error)(nil); errors.As(err, &ue) {
		return "", err
	}
	if err != nil || d.Login == nil {
		return "", nil // not a server that knows of this
	}
	return d.Login.Issuer, nil
}

func readAPIKey() (string, error) { return readSecretLine("API key: ") }

// readSecretLine reads one line without showing it.
func readSecretLine(prompt string) (string, error) {
	if f, ok := cliIn.(*os.File); ok && isTerminal(f.Fd()) {
		key, err := readPasswordNoEcho(f, cliErr, prompt)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(key), nil
	}
	b, err := io.ReadAll(io.LimitReader(cliIn, 1<<20))
	if err != nil {
		return "", err
	}
	line := string(b)
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	return strings.TrimSpace(line), nil
}

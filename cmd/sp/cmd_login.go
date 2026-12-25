package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

func cmdLogin(args []string) error {
	fs := cliFlagSet("login")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp login [--url URL]")
		fmt.Fprintln(cliErr, "Reads the API key from a no-echo prompt on a terminal, or from piped stdin,")
		fmt.Fprintln(cliErr, "checks it with a list call, and saves it to <config dir>/safepit/config.json (0600).")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: sp login [--url URL]")
	}
	base, _, _, err := cliResolveURL(*urlFlag)
	if err != nil {
		return err
	}
	key, err := readAPIKey()
	if err != nil {
		return err
	}
	if key == "" {
		return errors.New("no API key given")
	}
	// A new key for the server that is saved is checked the way it is reached.
	dest := ""
	if *urlFlag == "" && os.Getenv("SAFEPIT_URL") == "" {
		if dest, err = cliResolveSSH(""); err != nil {
			return err
		}
	}
	c, err := cliNewSSHClient(base, key, dest)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := c.ListSandboxes(ctx); err != nil {
		return cliError(base, err)
	}
	path, err := cliSaveConfig(cliConfig{URL: base, APIKey: key, SSH: dest})
	if err != nil {
		return err
	}
	fmt.Fprintf(cliOut, "logged in to %s (saved to %s)\n", base, path)
	return nil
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

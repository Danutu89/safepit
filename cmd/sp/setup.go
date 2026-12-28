package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// maxSetupFile bounds the script of --setup-file.
const maxSetupFile = 64 << 10

// setupTimeout is for each script or command that prepares a new sandbox.
const setupTimeout = time.Hour

// readSetupFile reads the script before there is a sandbox to run it in.
func readSetupFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("--setup-file: %w", err)
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.IsDir() {
		return nil, fmt.Errorf("--setup-file: %s is a directory, not a script", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxSetupFile+1))
	if err != nil {
		return nil, fmt.Errorf("--setup-file: %w", err)
	}
	switch {
	case len(b) > maxSetupFile:
		return nil, fmt.Errorf("--setup-file: %s is larger than 64 KiB", path)
	case strings.TrimSpace(string(b)) == "":
		return nil, fmt.Errorf("--setup-file: %s is empty", path)
	}
	return b, nil
}

// setup is what a new sandbox goes through before `sp create` gives its id away.
type setup struct {
	script []byte        // of --setup-file
	dev    *devcontainer // of --devcontainer
	upload bool          // the project of dev goes along
}

func (s setup) empty() bool { return s.script == nil && s.dev == nil }

// run does it, with all output on stderr: stdout is for the id. A sandbox whose
// setup fails is deleted, so nobody takes it for a ready one.
func (s setup) run(base string, c *client.Client, sb proto.Sandbox) error {
	if s.empty() {
		return nil
	}
	ctx, cancel := execSignalContext()
	defer cancel()
	err := s.steps(ctx, base, c, sb.ID)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		err = errors.New("the setup was interrupted")
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer dcancel()
	id := sanitizeCell(sb.ID)
	if derr := c.DeleteSandbox(dctx, sb.ID); derr != nil {
		return fmt.Errorf("%w\nThe sandbox %s is still there: %v", err, id, cliError(base, derr))
	}
	return fmt.Errorf("%w\nThe sandbox %s was deleted", err, id)
}

func (s setup) steps(ctx context.Context, base string, c *client.Client, id string) error {
	if s.script != nil {
		if err := runScript(ctx, base, c, id, s.script); err != nil {
			return err
		}
	}
	if s.dev != nil {
		return s.dev.setUp(ctx, base, c, id, s.upload)
	}
	return nil
}

// runScript runs a script as root in the default directory: with the program of
// its #! line, or else with sh.
func runScript(ctx context.Context, base string, c *client.Client, id string, script []byte) error {
	b := make([]byte, 8)
	rand.Read(b)
	// Relative for both: the file API and commands start in the same directory.
	name := ".safepit-setup-" + hex.EncodeToString(b)
	if err := c.WriteFile(ctx, id, name, script, 0o700); err != nil {
		return fmt.Errorf("upload the setup file: %w", cliError(base, err))
	}
	run := "sh ./" + name
	if strings.HasPrefix(string(script), "#!") {
		run = "./" + name
	}
	return setupCommand(ctx, base, c, id, "the setup file", proto.ExecRequest{Shell: run + `; code=$?; rm -f ./` + name + `; exit "$code"`})
}

// setupCommand runs one command of the setup and shows what it says.
func setupCommand(ctx context.Context, base string, c *client.Client, id, what string, req proto.ExecRequest) error {
	fmt.Fprintf(cliErr, "sp: running %s...\n", what)
	req.TimeoutMs = int(setupTimeout.Milliseconds())
	said, newline := "", true
	code, err := c.ExecStream(ctx, id, req, func(ev proto.ExecEvent) {
		switch ev.Type {
		case "stdout", "stderr":
			_, _ = io.WriteString(cliErr, ev.Data)
			if ev.Data != "" {
				newline = endsWithNewline(ev.Data)
			}
		case "error":
			said = ev.Data
		}
	})
	if !newline {
		fmt.Fprintln(cliErr)
	}
	switch {
	case err != nil:
		return fmt.Errorf("%s: %w", what, cliError(base, err))
	case code < 0:
		return sanitizeError(fmt.Errorf("%s did not finish: %s", what, cmp.Or(strings.TrimSpace(said), "it could not start, or took too long")))
	case code != 0:
		return fmt.Errorf("%s failed with exit code %d; its output is above", what, code)
	}
	return nil
}

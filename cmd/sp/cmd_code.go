package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// codeReady starts the SSH server of a sandbox that `sp code` made, so that the
// first connection of an editor finds it running, and says how to get in. The
// text goes to stderr: stdout has the id, for scripts.
func codeReady(ctx context.Context, base string, c *client.Client, sb proto.Sandbox) error {
	id := sanitizeCell(sb.ID)
	ready := sshConfigured()
	if ready {
		if err := startDevSSH(ctx, c, sb.ID, ""); err != nil {
			return fmt.Errorf("the sandbox %s was created, but SSH to it doesn't work: %w", id, cliError(base, err))
		}
	}
	host := id + sshHostSuffix
	fmt.Fprintln(cliErr)
	if !ready {
		fmt.Fprintln(cliErr, "First, once on this computer:  sp ssh-config --install")
	}
	fmt.Fprintf(cliErr, `Terminal   ssh %s
           then claude or codex; each asks you to log in the first time
           (codex: codex login --device-auth)
T3 Code    Settings > Environments > Add environment > SSH, host %s, user dev
Editors    Remote-SSH in VS Code or Cursor, host %s, user dev
Your code goes in /workspace. Delete the sandbox with: sp rm %s
`, host, host, host, id)
	return nil
}

// codeError adds what to do to the error of a server without the template.
func codeError(err error) error {
	var ae *client.APIError
	if errors.As(err, &ae) && (strings.Contains(ae.Message, "is not installed on the node") || strings.Contains(ae.Message, "unknown template")) {
		more := *ae
		more.Message += ". To install " + agentTemplate + ", run selfhost.sh on the server again with --coding-agent"
		return &more
	}
	return err
}

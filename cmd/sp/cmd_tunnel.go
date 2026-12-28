package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// sshHostSuffix is what `sp ssh-config` puts after a sandbox's id.
const sshHostSuffix = ".safepit"

// devSSHWait bounds `dev-ssh start`, a first start included.
const devSSHWait = 60 * time.Second

// cmdTunnel is `sp tunnel`: a TCP connection to a port of a sandbox, on stdin
// and stdout (an OpenSSH ProxyCommand) or on a local port. Nothing but the
// connection's bytes ever goes to stdout.
func cmdTunnel(args []string) error {
	fs := cliFlagSet("tunnel")
	urlFlag := fs.String("url", "", "gateway URL (default: $SAFEPIT_URL, saved URL, or http://localhost:8080)")
	sshFlag := fs.Bool("ssh", false, "start the sandbox's SSH server first, letting in the key of --identity")
	identity := fs.String("identity", "", "with --ssh, the private key whose public half is let in (default: ~/.ssh/"+sshKeyName+")")
	listen := fs.String("listen", "", "serve the tunnel on this local address (loopback only, e.g. 127.0.0.1:8022) instead of stdin and stdout")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp tunnel [flags] <id> <port>")
		fmt.Fprintln(cliErr, "Connects stdin and stdout to 127.0.0.1:<port> in the sandbox, which resumes first if it was paused for being idle.")
		fmt.Fprintln(cliErr, "<id> may end in "+sshHostSuffix+", as `sp ssh-config` names sandboxes for ssh.")
		cliPrintDefaults(fs)
	}
	rest, err := parseTwoArgs(fs, args)
	if err != nil {
		return err
	}
	if rest == nil {
		return nil // -h
	}
	id := strings.TrimSuffix(rest[0], sshHostSuffix)
	port, err := strconv.Atoi(rest[1])
	if err != nil || port <= 0 || port > 65535 {
		return fmt.Errorf("tunnel: bad port %q: a number from 1 to 65535", rest[1])
	}
	var ln net.Listener
	if *listen != "" {
		addr, err := loopbackAddr(*listen)
		if err != nil {
			return err
		}
		if ln, err = net.Listen("tcp", addr); err != nil {
			return fmt.Errorf("tunnel: %w", err)
		}
		defer ln.Close()
	}
	base, c, err := cliConnect(*urlFlag)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *sshFlag {
		if err := startDevSSH(ctx, c, id, *identity); err != nil {
			return cliError(base, err)
		}
	}
	if ln != nil {
		fmt.Fprintf(cliErr, "sp: forwarding %s to port %d of %s; Ctrl-C stops\n", ln.Addr(), port, id)
		return cliError(base, serveTunnels(ctx, c, ln, id, port))
	}
	t, err := c.OpenTunnel(ctx, id, port)
	if err != nil {
		return cliError(base, err)
	}
	defer t.Close()
	go func() {
		<-ctx.Done()
		t.Close()
	}()
	err = pipeTunnel(t, stdioConn{cliIn, cliOut}, closeStdout)
	if ctx.Err() != nil {
		return nil
	}
	return cliError(base, err)
}

// parseTwoArgs is parseOneArg for two arguments; nil, nil after -h.
func parseTwoArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 && !strings.HasPrefix(args[0], "-") && len(pos) < 2 {
		pos, args = append(pos, args[0]), args[1:]
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return nil, err
	}
	rest := fs.Args()
	for len(rest) > 0 && len(pos) < 2 && !strings.HasPrefix(rest[0], "-") {
		pos, rest = append(pos, rest[0]), rest[1:]
	}
	if len(pos) != 2 {
		return nil, fmt.Errorf("usage: sp %s [flags] <id> <port>", fs.Name())
	}
	return pos, noMoreArgs(fs, rest)
}

// loopbackAddr checks that addr is on this machine's loopback: a tunnel on any
// other address would open the sandbox to the network.
func loopbackAddr(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("tunnel: --listen %q: %v (e.g. 127.0.0.1:8022)", addr, err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return "", fmt.Errorf("tunnel: --listen %q: only a loopback address (127.0.0.1 or ::1) may be used", addr)
	}
	return net.JoinHostPort(host, port), nil
}

// pipeTunnel copies both ways until both ends have closed their side and the
// tunnel has ended. readDone is called once the sandbox's side said all it had
// to say. The error is the tunnel's, also one after the sandbox's side ended
// while local still sends; a local side that goes away is not one. After
// either it returns at once, though local may still be being read: a
// terminal's stdin has no end, and closing a connection ends the read.
func pipeTunnel(t *client.Tunnel, local io.ReadWriter, readDone func()) error {
	up := make(chan error, 1)
	go func() {
		_, err := io.Copy(t, onlyReader{local})
		if err == nil {
			err = t.CloseWrite()
		} else {
			t.Close() // nobody to write for any more
		}
		up <- err
	}()
	_, err := io.Copy(onlyWriter{local}, t)
	readDone()
	if err != nil {
		var we *localWriteError
		if errors.As(err, &we) {
			err = nil // the local side left
		}
		t.Close()
		return err
	}
	select {
	case err = <-up:
	case <-t.Done():
		return t.Wait()
	}
	var re *localReadError
	switch {
	case errors.As(err, &re):
		return nil // the local side left
	case err != nil:
		return err // a write of the tunnel's: Write says why it ended, if it knows
	}
	return t.Wait()
}

// onlyWriter keeps io.Copy from using ReadFrom, and tells apart a failed write.
type onlyWriter struct{ w io.Writer }

type localWriteError struct{ err error }

func (e *localWriteError) Error() string { return e.err.Error() }

func (o onlyWriter) Write(p []byte) (int, error) {
	n, err := o.w.Write(p)
	if err != nil {
		return n, &localWriteError{err}
	}
	return n, nil
}

// onlyReader keeps io.Copy from using WriteTo, and tells apart a failed read.
type onlyReader struct{ r io.Reader }

type localReadError struct{ err error }

func (e *localReadError) Error() string { return e.err.Error() }

func (o onlyReader) Read(p []byte) (int, error) {
	n, err := o.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, &localReadError{err}
	}
	return n, err
}

// stdioConn is stdin and stdout as one connection, for a ProxyCommand.
type stdioConn struct {
	io.Reader
	io.Writer
}

// closeStdout tells the reader of stdout that the sandbox's side is done.
func closeStdout() {
	if c, ok := cliOut.(io.Closer); ok {
		_ = c.Close()
	}
}

// serveTunnels opens a tunnel for each connection to ln until ctx ends.
func serveTunnels(ctx context.Context, c *client.Client, ln net.Listener, id string, port int) error {
	// Whoever starts it opens the program that connects next: the sandbox may
	// wake meanwhile.
	wakeAhead(c, id)
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func() {
			defer conn.Close()
			t, err := c.OpenTunnel(ctx, id, port)
			if err != nil {
				fmt.Fprintln(cliErr, "sp:", sanitizeCell(err.Error()))
				return
			}
			defer t.Close()
			tc := conn.(*net.TCPConn)
			if err := pipeTunnel(t, tc, func() { _ = tc.CloseWrite() }); err != nil && ctx.Err() == nil {
				fmt.Fprintln(cliErr, "sp:", sanitizeCell(err.Error()))
			}
		}()
	}
}

// startDevSSH runs `dev-ssh start` in the sandbox, as root, with the public
// key of identity on its stdin: it lets the key in for dev, and starts sshd if
// it isn't running.
func startDevSSH(ctx context.Context, c *client.Client, id, identity string) error {
	pub, err := sshPublicKey(identity)
	if err != nil {
		return err
	}
	res, err := c.Exec(ctx, id, proto.ExecRequest{
		Shell:     "command -v dev-ssh >/dev/null 2>&1 || exit 127; exec dev-ssh start",
		Stdin:     pub,
		TimeoutMs: int(devSSHWait / time.Millisecond),
	})
	if err != nil {
		return fmt.Errorf("start the SSH server: %w", err)
	}
	switch {
	case res.ExitCode == 0:
		return nil
	case res.ExitCode == 127:
		sb, gerr := c.GetSandbox(ctx, id)
		if gerr == nil && (sb.Template == "coding-agent" || sb.Template == "desktop" || sb.Template == "navi" || sb.Template == "t3os") {
			return fmt.Errorf("sandbox %s has no SSH server: the image of its template %s was built before SSH support; rebuild it (scripts/build-rootfs.sh) and create a new sandbox", id, sb.Template)
		}
		name := "its template"
		if gerr == nil {
			name = "its template " + sb.Template
		}
		return fmt.Errorf("sandbox %s has no SSH server: %s has no dev-ssh; use the coding-agent, desktop, navi or t3os template", id, name)
	case res.TimedOut:
		return fmt.Errorf("the SSH server of %s didn't start within %s", id, devSSHWait)
	}
	msg := strings.TrimSpace(res.Stderr)
	if msg == "" {
		msg = res.Error
	}
	return fmt.Errorf("the SSH server of %s didn't start (exit %d): %s", id, res.ExitCode, msg)
}

// sshKeyName is the key `sp ssh-config` makes, in ~/.ssh.
const sshKeyName = "safepit_ed25519"

// sshPublicKey is the public key of the private key at path (default
// ~/.ssh/safepit_ed25519), in authorized_keys form: from path.pub, or from the
// key itself when it has no passphrase.
func sshPublicKey(path string) (string, error) {
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, ".ssh", sshKeyName)
	}
	if b, err := os.ReadFile(path + ".pub"); err == nil {
		k, _, _, _, err := ssh.ParseAuthorizedKey(b)
		if err != nil {
			return "", fmt.Errorf("%s.pub is not a public key: %v", path, err)
		}
		return string(ssh.MarshalAuthorizedKey(k)), nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("no SSH key at %s: run `sp ssh-config` once, or give --identity", path)
	}
	if err != nil {
		return "", err
	}
	k, err := ssh.ParsePrivateKey(b)
	if err != nil {
		return "", fmt.Errorf("the public key of %s can't be read (%v): put it beside it as %s.pub", path, err, path)
	}
	return string(ssh.MarshalAuthorizedKey(k.PublicKey())), nil
}

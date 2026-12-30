package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/client"
)

// checkSSHDest checks what the user gives as user@server. It becomes an argument
// of ssh, for which a leading dash would be an option.
func checkSSHDest(dest string) error {
	if dest == "" || dest[0] == '-' || strings.ContainsFunc(dest, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return fmt.Errorf("%q is not an SSH destination: want user@server, as for ssh", dest)
	}
	return nil
}

// sshArgs are the arguments of ssh for dest, with what comes after it. The
// options hold whatever the user's configuration has for this server.
func sshArgs(dest string, options []string, command ...string) []string {
	args := append([]string{"-T", "-o", "ConnectTimeout=20", "-o", "RemoteCommand=none"}, options...)
	return append(append(args, "--", dest), command...)
}

// sshParallel is how many requests at once go through ssh to dest. Each connection
// is an ssh of its own. Where they can't share a login it is a login too, and with
// ten of those under way, anybody's, sshd begins to refuse some (MaxStartups).
func sshParallel(dest string) int {
	if share, _ := newSSHShare(dest); share == nil {
		return 4
	}
	return 8 // the user's own configuration may still not share
}

// cliNewSSHClient is cliNewClient for a gateway that listens on the loopback of
// the SSH server dest; an empty dest is a gateway that is reached directly.
func cliNewSSHClient(base, key, dest string) (*client.Client, error) {
	if dest == "" {
		return cliNewClient(base, key)
	}
	parallel := sshParallel(dest)
	// No proxy: the address is the server's own.
	tr := &http.Transport{
		MaxIdleConns:        parallel,
		MaxIdleConnsPerHost: parallel,
		IdleConnTimeout:     90 * time.Second,
		DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			c, err := dialSSH(dest, addr)
			if err != nil {
				return nil, err // not a nil *sshConn
			}
			return c, nil
		},
	}
	return client.New(client.Config{BaseURL: base, APIKey: key, UserAgent: "sp/" + version, HTTPClient: &http.Client{Transport: tr}, Parallel: parallel})
}

// sshError is a connection through ssh that failed, with what ssh said.
type sshError struct{ dest, said string }

func (e *sshError) Error() string {
	if e.said == "" {
		return "the SSH connection to " + e.dest + " ended"
	}
	return "cannot reach the server through ssh " + e.dest + ": " + e.said
}

// sshConn is a TCP connection from the SSH server, on the stdin and stdout of
// `ssh -W`. The user's own ssh makes it, with its configuration, keys and agent.
type sshConn struct {
	dest string
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *os.File
	said bytes.Buffer // stderr, to be read after the end
	once sync.Once
	err  error // how ssh ended, after once

	// onAnswer, if set, runs once, when the first bytes arrive.
	onAnswer func()

	mu     sync.Mutex
	closed bool
}

// startSSH starts ssh for a connection to addr.
func startSSH(dest, addr string, options []string) (*sshConn, error) {
	options = append([]string{"-o", "ServerAliveInterval=30", "-W", addr}, options...)
	c := &sshConn{dest: dest, cmd: exec.Command("ssh", sshArgs(dest, options)...)}
	c.cmd.Stderr = &c.said
	// A master that stays behind may hold stderr open.
	c.cmd.WaitDelay = time.Second
	var err error
	if c.in, err = c.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	// Not StdoutPipe: Wait would close it with an answer still unread in it.
	out, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	c.out, c.cmd.Stdout = out, w
	err = c.cmd.Start()
	w.Close()
	if err != nil {
		out.Close()
		return nil, fmt.Errorf("ssh: %w", err)
	}
	return c, nil
}

// end waits for ssh, which has closed its side or was killed, and returns why it
// ended: nil after a connection that was closed in order.
func (c *sshConn) end() error {
	c.once.Do(func() {
		var exit *exec.ExitError
		if err := c.cmd.Wait(); errors.As(err, &exit) {
			said := strings.TrimSpace(c.said.String())
			if len(said) > 2000 {
				said = said[len(said)-2000:]
			}
			c.err = &sshError{c.dest, said}
		}
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	return c.err
}

func (c *sshConn) Read(p []byte) (int, error) {
	n, err := c.out.Read(p)
	if n > 0 && c.onAnswer != nil {
		c.onAnswer()
		c.onAnswer = nil
	}
	if err == nil || n > 0 {
		return n, nil
	}
	if why := c.end(); why != nil {
		return 0, why
	}
	return 0, err
}

func (c *sshConn) Write(p []byte) (int, error) {
	n, err := c.in.Write(p)
	if err != nil {
		// Nobody reads there: ssh is ending.
		if why := c.end(); why != nil {
			err = why
		}
	}
	return n, err
}

func (c *sshConn) Close() error {
	c.mu.Lock()
	first := !c.closed
	c.closed = true
	c.mu.Unlock()
	if first {
		c.in.Close()
		_ = c.cmd.Process.Kill()
		c.out.Close()
		go c.end()
	}
	return nil
}

type sshAddr string

func (sshAddr) Network() string  { return "ssh" }
func (a sshAddr) String() string { return string(a) }

func (c *sshConn) LocalAddr() net.Addr  { return sshAddr("local") }
func (c *sshConn) RemoteAddr() net.Addr { return sshAddr(c.dest) }

// Deadlines aren't needed: net/http ends a request by closing its connection.
func (c *sshConn) SetDeadline(time.Time) error      { return errors.ErrUnsupported }
func (c *sshConn) SetReadDeadline(time.Time) error  { return errors.ErrUnsupported }
func (c *sshConn) SetWriteDeadline(time.Time) error { return errors.ErrUnsupported }

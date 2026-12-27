package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// One SSH connection for the commands that follow each other.
//
// Logging in to the server takes several round trips and the keys of both sides,
// far longer than what most commands ask of the gateway. So the first ssh stays
// in the background for a while, as OpenSSH's own ControlPersist does it, and the
// next commands open a channel in its connection.

const (
	// sshPersistEnv is how long it stays after its last use; 0 for not at all.
	sshPersistEnv     = "SAFEPIT_SSH_PERSIST"
	sshPersistDefault = 10 * time.Minute
	// maxSSHSocket is the longest path for its socket. ssh makes it under a name
	// 17 characters longer, and macOS takes 103.
	maxSSHSocket = 103 - 17
)

var (
	// A connection used this recently is taken to work still.
	sshShareFresh = 15 * time.Second
	// sshShareAnswer is how long an older one has to bring an answer.
	sshShareAnswer = 2 * time.Second
)

// sshShare is the connection to one server that commands share.
type sshShare struct {
	socket  string
	persist time.Duration
}

// newSSHShare returns nil when each command is to have a connection of its own.
func newSSHShare(dest string) (*sshShare, error) {
	persist := sshPersistDefault
	if v := os.Getenv(sshPersistEnv); v != "" {
		var err error
		if persist, err = time.ParseDuration(v); err != nil || persist < 0 || persist > 0 && persist < time.Second {
			return nil, fmt.Errorf("%s=%q: want a time of at least 1s such as 10m, or 0 for a new SSH connection each time", sshPersistEnv, v)
		}
	}
	if persist == 0 {
		return nil, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, nil
	}
	dir := filepath.Join(cache, "safepit")
	// Whoever can open the socket is logged in to the server.
	if os.MkdirAll(dir, 0o700) != nil {
		return nil, nil
	}
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return nil, nil
	}
	// Another name after a change of the user's configuration, where dest may
	// have become another server.
	name := dest
	if home, err := os.UserHomeDir(); err == nil {
		if st, err := os.Stat(filepath.Join(home, ".ssh", "config")); err == nil {
			name += fmt.Sprintf("\n%d %d", st.Size(), st.ModTime().UnixNano())
		}
	}
	sum := sha256.Sum256([]byte(name))
	socket := filepath.Join(dir, "ssh-"+hex.EncodeToString(sum[:8]))
	// In a ControlPath, ssh expands % and $ and splits at spaces.
	if len(socket) > maxSSHSocket || strings.ContainsFunc(socket, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+@", r))
	}) {
		return nil, nil
	}
	return &sshShare{socket, persist}, nil
}

func (s *sshShare) options() []string {
	return []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + s.socket,
		"-o", "ControlPersist=" + strconv.Itoa(int(s.persist/time.Second)),
	}
}

// used is when the connection was last taken, or false when there is none.
func (s *sshShare) used() (time.Time, bool) {
	st, err := os.Lstat(s.socket)
	if err != nil {
		return time.Time{}, false
	}
	// A socket without its ssh is left after a crash.
	c, err := net.DialTimeout("unix", s.socket, time.Second)
	if err != nil {
		s.leave()
		return time.Time{}, false
	}
	c.Close()
	return st.ModTime(), true
}

func (s *sshShare) take() {
	now := time.Now()
	_ = os.Chtimes(s.socket, now, now)
}

// leave makes the next ssh start a connection of its own. What still runs in the
// old one keeps it.
func (s *sshShare) leave() { _ = os.Remove(s.socket) }

// sshSharedByUser reports whether the user's configuration shares connections to
// dest already. Theirs may be the only one that gets in without a question.
func sshSharedByUser(dest string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", sshArgs(dest, []string{"-G"})...)
	cmd.WaitDelay = time.Second
	out, _ := cmd.Output()
	for line := range strings.Lines(string(out)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "controlpath "); ok && v != "none" {
			return true
		}
	}
	return false
}

// dialSSH returns a connection to addr as the SSH server dest sees it. It doesn't
// wait for a new ssh to connect: that fails in the first Read or Write.
func dialSSH(dest, addr string) (*sshConn, error) {
	share, err := newSSHShare(dest)
	if err != nil {
		return nil, err
	}
	if share == nil {
		return startSSH(dest, addr, nil)
	}
	if used, ok := share.used(); ok {
		c, err := startSSH(dest, addr, share.options())
		if err != nil {
			return nil, err
		}
		// After a sleep or on another network nothing comes back, and ssh notices
		// only much later.
		if time.Since(used) < sshShareFresh || c.answers(addr, sshShareAnswer) {
			share.take()
			return c, nil
		}
		c.Close()
		share.leave()
	}
	if sshSharedByUser(dest) {
		return startSSH(dest, addr, nil)
	}
	c, err := startSSH(dest, addr, share.options())
	if err != nil {
		return nil, err
	}
	c.onAnswer = func() { share.hurry(dest) }
	return c, nil
}

// hurry makes both ends of a new connection send small packets at once. OpenSSH
// turns Nagle's algorithm off (TCP_NODELAY) only when a connection gets a
// session, and `ssh -W` is none: an answer in several small parts then waits
// 40 ms for a delayed acknowledgement. So a session comes and goes in it, beside
// the command and without holding it up. Where that isn't allowed the connection
// works as well, only slower.
func (s *sshShare) hurry(dest string) {
	if _, err := os.Lstat(s.socket); err != nil {
		return // nothing is shared, and this would log in once more
	}
	cmd := exec.Command("ssh", sshArgs(dest, []string{"-o", "BatchMode=yes", "-o", "ControlMaster=no", "-o", "ControlPath=" + s.socket}, "true")...)
	// It may outlive this command, and a Ctrl-C in it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}

// answers reports whether the gateway at addr answers on c in time. A connection
// that doesn't is of no use any more.
func (c *sshConn) answers(addr string, wait time.Duration) bool {
	late := time.AfterFunc(wait, func() { c.Close() })
	defer late.Stop()
	if _, err := io.WriteString(c, "GET /healthz HTTP/1.1\r\nHost: "+addr+"\r\n\r\n"); err != nil {
		return false
	}
	br := bufio.NewReader(c)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	n, err := io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	return err == nil && n < 64<<10 && !res.Close && br.Buffered() == 0 && late.Stop()
}

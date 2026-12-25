package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
)

const (
	sshBlockStart = "# safepit start"
	sshBlockEnd   = "# safepit end"
	// sshKnownHosts keeps the host keys of sandboxes apart from the user's.
	sshKnownHosts = "safepit_known_hosts"
)

// sshSelfPath is the absolute path of this sp, for the ProxyCommand: an editor
// started from the Dock or a menu doesn't have the shell's PATH. A variable for
// the tests.
var sshSelfPath = func() (string, error) {
	// Through PATH, a link such as /opt/homebrew/bin/sp stays the link, which
	// outlives an upgrade.
	if !strings.ContainsRune(os.Args[0], filepath.Separator) {
		if p, err := exec.LookPath(os.Args[0]); err == nil {
			return filepath.Abs(p)
		}
	}
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}

// cmdSSHConfig is `sp ssh-config`: the OpenSSH configuration that makes every
// <id>.safepit a host, through `sp tunnel`.
func cmdSSHConfig(args []string) error {
	fs := cliFlagSet("ssh-config")
	fs.Bool("print", false, "print the configuration (the default)")
	install := fs.Bool("install", false, "write it to ~/.ssh/config, between '"+sshBlockStart+"' and '"+sshBlockEnd+"'")
	file := fs.String("config", "", "with --install, this file instead of ~/.ssh/config")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp ssh-config [--print | --install]")
		fmt.Fprintln(cliErr, "Makes <id>.safepit an SSH host, for ssh, VS Code, Cursor, Zed and T3 Code.")
		fmt.Fprintln(cliErr, "Both make the key ~/.ssh/"+sshKeyName+" if it doesn't exist.")
		cliPrintDefaults(fs)
	}
	if done, err := cliParse(fs, args); done || err != nil {
		return err
	}
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return err
	}
	block, err := makeSSHBlock()
	if err != nil {
		return err
	}
	warnEnvOnly()
	if !*install {
		_, err := fmt.Fprint(cliOut, block)
		return err
	}
	return installSSHConfig(*file, block)
}

// makeSSHBlock returns the configuration, and makes the key it names if there
// is none.
func makeSSHBlock() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".ssh")
	if err := ensureSSHDir(dir); err != nil {
		return "", err
	}
	if err := ensureSSHKey(filepath.Join(dir, sshKeyName)); err != nil {
		return "", err
	}
	self, err := sshSelfPath()
	if err != nil {
		return "", fmt.Errorf("ssh-config: the path of sp: %w", err)
	}
	return sshConfigBlock(self), nil
}

// installSSHConfig writes block to path, by default ~/.ssh/config.
func installSSHConfig(path, block string) error {
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		path = filepath.Join(home, ".ssh", "config")
	}
	changed, err := installSSHBlock(path, block)
	if err != nil {
		return err
	}
	if changed {
		fmt.Fprintf(cliErr, "sp: %s: written; connect with `ssh <id>.safepit`\n", path)
	} else {
		fmt.Fprintf(cliErr, "sp: %s: already up to date\n", path)
	}
	return nil
}

// sshConfigured reports whether `sp ssh-config --install` was run here.
func sshConfigured() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(home, ".ssh", sshKeyName))
	return err == nil && strings.Contains(string(b), sshBlockStart+"\n")
}

// sshConfigBlock is what goes between the markers. It ends with `Host *`, so
// that what the file has after it applies to every host again.
func sshConfigBlock(self string) string {
	// ssh expands % in the ProxyCommand, then gives it to a shell.
	cmd := strings.ReplaceAll(shellQuote(self), "%", "%%") + " tunnel --ssh %h 22"
	return sshBlockStart + `
# Written by sp ssh-config: what is between these two lines is replaced.
Host *.safepit
  ProxyCommand ` + cmd + `
  User dev
  IdentityFile ~/.ssh/` + sshKeyName + `
  IdentitiesOnly yes
  StrictHostKeyChecking accept-new
  UserKnownHostsFile ~/.ssh/` + sshKnownHosts + `
  ForwardAgent no
Host *
` + sshBlockEnd + "\n"
}

func ensureSSHDir(dir string) error {
	st, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		return os.Chmod(dir, 0o700) // whatever the umask
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("ssh-config: %s is not a directory", dir)
	}
	return nil
}

// ensureSSHKey makes the key of Safepit's hosts at path, if there is none. An
// existing key is never written over.
func ensureSSHKey(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := os.Lstat(path + ".pub"); err == nil {
		return fmt.Errorf("ssh-config: %s.pub exists without its private key; move it away and run this again", path)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	block, err := ssh.MarshalPrivateKey(priv, "safepit")
	if err != nil {
		return err
	}
	spub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return err
	}
	if err := writeNew(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return err
	}
	line := bytes.TrimSuffix(ssh.MarshalAuthorizedKey(spub), []byte("\n"))
	if err := writeNew(path+".pub", append(line, " safepit\n"...), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(cliErr, "sp: made the SSH key %s for sandboxes\n", path)
	return nil
}

// writeNew writes a file that must not exist yet.
func writeNew(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// warnEnvOnly says when what sp tunnel needs comes only from this shell's
// environment, which an editor started from the Dock or a menu doesn't have.
func warnEnvOnly() {
	cfg, _, err := cliLoadConfig()
	if err != nil {
		return
	}
	if os.Getenv("SAFEPIT_API_KEY") != "" && cfg.APIKey == "" {
		fmt.Fprintln(cliErr, "sp: warning: the API key is only in SAFEPIT_API_KEY; editors started outside this shell don't see it. Run `sp login` to save it")
	} else if cfg.APIKey == "" {
		fmt.Fprintln(cliErr, "sp: warning: no API key is saved; run `sp login` before connecting")
	}
	if u := os.Getenv("SAFEPIT_URL"); u != "" && cfg.URL == "" {
		fmt.Fprintln(cliErr, "sp: warning: the gateway URL is only in SAFEPIT_URL; editors started outside this shell don't see it. Run `sp login --url` to save it")
	}
}

// installSSHBlock puts block in the file at path: in place of the one between
// the markers, or at the top, where its values win (ssh keeps the first one).
// A file whose markers are broken is left alone. A link stays a link, and the
// file keeps its mode.
func installSSHBlock(path, block string) (changed bool, err error) {
	target := path
	if t, err := filepath.EvalSymlinks(path); err == nil {
		target = t
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	old, err := os.ReadFile(target)
	mode := os.FileMode(0o600)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if _, lerr := os.Lstat(path); lerr == nil {
			return false, fmt.Errorf("ssh-config: %s is a link to a file that doesn't exist", path)
		}
	case err != nil:
		return false, err
	default:
		st, err := os.Stat(target)
		if err != nil {
			return false, err
		}
		mode = st.Mode().Perm()
	}
	updated, err := withSSHBlock(string(old), block)
	if err != nil {
		return false, fmt.Errorf("ssh-config: %s: %w; fix it by hand, it was not changed", path, err)
	}
	if updated == string(old) {
		return false, nil
	}
	return true, writeAtomic(target, []byte(updated), mode)
}

// withSSHBlock is text with block in it.
func withSSHBlock(text, block string) (string, error) {
	lines := strings.SplitAfter(text, "\n")
	start, end := -1, -1
	for i, l := range lines {
		switch strings.TrimRight(l, " \t\r\n") {
		case sshBlockStart:
			if start >= 0 {
				return "", errors.New("'" + sshBlockStart + "' is there twice")
			}
			start = i
		case sshBlockEnd:
			if end >= 0 {
				return "", errors.New("'" + sshBlockEnd + "' is there twice")
			}
			end = i
		}
	}
	switch {
	case start < 0 && end < 0:
		if text == "" {
			return block, nil
		}
		return block + "\n" + text, nil
	case start < 0 || end < 0 || end < start:
		return "", errors.New("its '" + sshBlockStart + "' and '" + sshBlockEnd + "' lines don't make a block")
	}
	return strings.Join(lines[:start], "") + block + strings.Join(lines[end+1:], ""), nil
}

// writeAtomic replaces path with b in one rename, in its own directory.
func writeAtomic(path string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".sp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // after the rename, nothing is there
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

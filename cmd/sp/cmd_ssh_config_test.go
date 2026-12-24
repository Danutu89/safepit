//go:build linux || darwin

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeSelf is an sp at a path that needs quoting and escaping, which writes the
// arguments ssh runs it with to a file, one per line.
func fakeSelf(t *testing.T) (path, argsFile string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "a b%h'c")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	argsFile = filepath.Join(t.TempDir(), "args")
	path = filepath.Join(dir, "sp")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > '" + argsFile + "'\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := sshSelfPath
	sshSelfPath = func() (string, error) { return path, nil }
	t.Cleanup(func() { sshSelfPath = old })
	return path, argsFile
}

func needSSH(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh client")
	}
	return p
}

// sshG is what the real ssh makes of file for host.
func sshG(t *testing.T, file, host string) map[string]string {
	t.Helper()
	out, err := exec.Command(needSSH(t), "-G", "-F", file, host).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh -G: %v\n%s", err, out)
	}
	m := map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(l, " "); ok {
			if _, seen := m[k]; !seen {
				m[k] = v
			}
		}
	}
	return m
}

func sshConfigCLI(t *testing.T, args ...string) (stdout, stderr string) {
	t.Helper()
	stdout, stderr, err := runCLI(t, "", func() error { return cmdSSHConfig(args) })
	if err != nil {
		t.Fatalf("ssh-config %v: %v (stderr %q)", args, err, stderr)
	}
	return stdout, stderr
}

func TestSSHConfigPrintIsWhatSSHReads(t *testing.T) {
	home := setupTestHome(t)
	_, argsFile := fakeSelf(t)
	out, stderr := sshConfigCLI(t) // --print is the default
	if !strings.HasPrefix(out, sshBlockStart+"\n") || !strings.HasSuffix(out, "Host *\n"+sshBlockEnd+"\n") {
		t.Fatalf("block:\n%s", out)
	}
	if !strings.Contains(stderr, "made the SSH key") || !strings.Contains(stderr, "sp login") {
		t.Errorf("stderr: %q", stderr)
	}
	// Options of the user after the block stay global, and lose to it.
	file := filepath.Join(home, "cfg")
	if err := os.WriteFile(file, []byte(out+"\nForwardAgent yes\nUser someone\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := sshG(t, file, "sbabcdefghijklmnop.safepit")
	want := map[string]string{
		"user":                  "dev",
		"identitiesonly":        "yes",
		"stricthostkeychecking": "accept-new",
		"forwardagent":          "no",
		"identityfile":          "~/.ssh/" + sshKeyName,
	}
	for k, v := range want {
		if g[k] != v {
			t.Errorf("%s: %q, want %q", k, g[k], v)
		}
	}
	// ssh expands ~ from the passwd entry, not $HOME.
	if !strings.HasSuffix(g["userknownhostsfile"], "/.ssh/"+sshKnownHosts) {
		t.Errorf("userknownhostsfile: %q", g["userknownhostsfile"])
	}
	if other := sshG(t, file, "example.com"); other["forwardagent"] != "yes" || other["user"] != "someone" {
		t.Errorf("another host: forwardagent=%q user=%q", other["forwardagent"], other["user"])
	}

	// ssh runs the ProxyCommand: the path, with its space, % and quote, arrives
	// whole, and %h is the host. Nothing of the user's real home is used: ssh
	// takes ~ from the passwd entry.
	cmd := exec.Command(needSSH(t), "-F", file, "-o", "BatchMode=yes", "-o", "ConnectTimeout=5",
		"-o", "UserKnownHostsFile="+filepath.Join(home, "kh"), "-o", "IdentityFile="+filepath.Join(home, "id"),
		"sbabcdefghijklmnop.safepit", "true")
	cmd.Env = append(os.Environ(), "HOME="+home)
	_ = cmd.Run() // the fake sp is no SSH server
	b, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("ssh didn't run the ProxyCommand: %v", err)
	}
	if got := strings.Fields(string(b)); strings.Join(got, " ") != "tunnel --ssh sbabcdefghijklmnop.safepit 22" {
		t.Fatalf("the ProxyCommand got %q", got)
	}
}

func TestSSHConfigInstall(t *testing.T) {
	home := setupTestHome(t)
	fakeSelf(t)
	dir := filepath.Join(home, ".ssh")
	config := filepath.Join(dir, "config")
	_, stderr := sshConfigCLI(t, "--install")
	if !strings.Contains(stderr, "written") {
		t.Errorf("stderr: %q", stderr)
	}
	for path, want := range map[string]os.FileMode{dir: 0o700 | os.ModeDir, config: 0o600, filepath.Join(dir, sshKeyName): 0o600} {
		if st, err := os.Stat(path); err != nil || st.Mode() != want {
			t.Errorf("%s: %v %v, want %v", path, st.Mode(), err, want)
		}
	}
	key, _ := os.ReadFile(filepath.Join(dir, sshKeyName))
	first, _ := os.ReadFile(config)
	st1, _ := os.Stat(config)

	// A second run changes nothing, the key included.
	time.Sleep(10 * time.Millisecond)
	_, stderr = sshConfigCLI(t, "--install")
	if !strings.Contains(stderr, "up to date") || strings.Contains(stderr, "made the SSH key") {
		t.Errorf("second run: %q", stderr)
	}
	again, _ := os.ReadFile(config)
	st2, _ := os.Stat(config)
	key2, _ := os.ReadFile(filepath.Join(dir, sshKeyName))
	if !bytes.Equal(first, again) || !st1.ModTime().Equal(st2.ModTime()) || !bytes.Equal(key, key2) {
		t.Error("a second run wrote again")
	}
}

// An existing file: the block goes on top; an old block is replaced where it
// is, with what is around it as it was; the mode and a link are kept.
func TestSSHConfigInstallKeepsTheFile(t *testing.T) {
	home := setupTestHome(t)
	fakeSelf(t)
	dir := filepath.Join(home, ".ssh")
	os.MkdirAll(dir, 0o700)
	real := filepath.Join(home, "dotfiles", "ssh_config")
	os.MkdirAll(filepath.Dir(real), 0o755)
	mine := "Host work\n  HostName work.example\n"
	if err := os.WriteFile(real, []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "config")
	if err := os.Symlink(real, config); err != nil {
		t.Fatal(err)
	}
	block, _ := sshConfigCLI(t)
	sshConfigCLI(t, "--install")
	got, _ := os.ReadFile(real)
	if string(got) != block+"\n"+mine {
		t.Fatalf("on top:\n%s", got)
	}
	if l, err := os.Readlink(config); err != nil || l != real {
		t.Errorf("the link: %q %v", l, err)
	}
	if st, _ := os.Stat(real); st.Mode().Perm() != 0o644 {
		t.Errorf("mode: %v", st.Mode())
	}

	// An old block in the middle, replaced there.
	old := "Host a\n  User x\n" + sshBlockStart + "\nHost *.safepit\n  User old\n" + sshBlockEnd + "\nHost b\n  User y\n"
	os.WriteFile(real, []byte(old), 0o644)
	sshConfigCLI(t, "--install")
	got, _ = os.ReadFile(real)
	if string(got) != "Host a\n  User x\n"+block+"Host b\n  User y\n" {
		t.Fatalf("in place:\n%s", got)
	}
	if entries, _ := os.ReadDir(filepath.Dir(real)); len(entries) != 1 {
		t.Errorf("left beside it: %v", entries)
	}
}

func TestSSHConfigBrokenMarkers(t *testing.T) {
	home := setupTestHome(t)
	fakeSelf(t)
	dir := filepath.Join(home, ".ssh")
	os.MkdirAll(dir, 0o700)
	config := filepath.Join(dir, "config")
	for _, text := range []string{
		sshBlockStart + "\nHost x\n",
		"Host x\n" + sshBlockEnd + "\n",
		sshBlockEnd + "\n" + sshBlockStart + "\n",
		sshBlockStart + "\n" + sshBlockEnd + "\n" + sshBlockStart + "\n" + sshBlockEnd + "\n",
		sshBlockStart + "\n" + sshBlockStart + "\n" + sshBlockEnd + "\n",
	} {
		os.WriteFile(config, []byte(text), 0o600)
		_, _, err := runCLI(t, "", func() error { return cmdSSHConfig([]string{"--install"}) })
		if err == nil || !strings.Contains(err.Error(), "not changed") {
			t.Errorf("%q: %v", text, err)
		}
		if got, _ := os.ReadFile(config); string(got) != text {
			t.Errorf("%q was changed to %q", text, got)
		}
	}
}

// The key is never written over; a .pub alone is refused.
func TestSSHConfigKey(t *testing.T) {
	home := setupTestHome(t)
	fakeSelf(t)
	dir := filepath.Join(home, ".ssh")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, sshKeyName), []byte("mine"), 0o600)
	if _, stderr := sshConfigCLI(t); strings.Contains(stderr, "made") {
		t.Errorf("stderr: %q", stderr)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, sshKeyName)); string(b) != "mine" {
		t.Error("the key was written over")
	}
	os.Remove(filepath.Join(dir, sshKeyName))
	os.WriteFile(filepath.Join(dir, sshKeyName+".pub"), []byte("ssh-ed25519 AAAA"), 0o644)
	if _, _, err := runCLI(t, "", func() error { return cmdSSHConfig(nil) }); err == nil || !strings.Contains(err.Error(), "without its private key") {
		t.Errorf("a .pub alone: %v", err)
	}
}

// A key in the environment only: editors started from the Dock don't have it.
func TestSSHConfigWarnsAboutTheEnvironment(t *testing.T) {
	setupTestHome(t)
	fakeSelf(t)
	t.Setenv("SAFEPIT_API_KEY", "sp_test")
	if _, stderr := sshConfigCLI(t); !strings.Contains(stderr, "only in SAFEPIT_API_KEY") {
		t.Errorf("stderr: %q", stderr)
	}
}

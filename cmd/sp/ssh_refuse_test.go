//go:build linux || darwin

package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What is in the way of ~/.ssh is named, and stays as it is.
func TestSSHConfigThatCannotBeWritten(t *testing.T) {
	const config, key = ".ssh/config", ".ssh/" + sshKeyName
	for name, tc := range map[string]struct {
		make func(home string) error
		want string
		kept string // still there, and nothing written beside it
	}{
		"~/.ssh is a file":           {func(h string) error { return os.WriteFile(filepath.Join(h, ".ssh"), []byte("x"), 0o600) }, "is not a directory", ".ssh"},
		"~/.ssh is a link to itself": {func(h string) error { return os.Symlink(".ssh", filepath.Join(h, ".ssh")) }, "too many", ".ssh"},
		"the config links to nothing": {func(h string) error {
			return errors.Join(os.Mkdir(filepath.Join(h, ".ssh"), 0o700), os.Symlink("gone", filepath.Join(h, config)))
		}, "a link to a file that doesn't exist", config},
		"the config links to itself": {func(h string) error {
			return errors.Join(os.Mkdir(filepath.Join(h, ".ssh"), 0o700), os.Symlink("config", filepath.Join(h, config)))
		}, "too many", config},
		"the config is a directory": {func(h string) error { return os.MkdirAll(filepath.Join(h, config), 0o700) }, "is a directory", config},
	} {
		home := setupTestHome(t)
		fakeSelf(t)
		if err := tc.make(home); err != nil {
			t.Fatal(err)
		}
		before, err := os.Lstat(filepath.Join(home, tc.kept))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := sp(t, "", "ssh-config", "--install"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
		if after, err := os.Lstat(filepath.Join(home, tc.kept)); err != nil || after.Mode() != before.Mode() || after.Size() != before.Size() {
			t.Errorf("%s: %s is not what it was: %v", name, tc.kept, err)
		}
		for _, f := range leftIn(t, home) {
			if f != ".ssh" && f != tc.kept && f != key && f != key+".pub" {
				t.Errorf("%s: left %s", name, f)
			}
		}
	}

	// A path of sp that is not known makes no block.
	setupTestHome(t)
	fakeSelf(t)
	sshSelfPath = func() (string, error) { return "", errors.New("no such program") }
	if _, out, _, err := sp(t, "", "ssh-config"); err == nil || !strings.Contains(err.Error(), "the path of sp") || out != "" {
		t.Errorf("without a path: %q, %v", out, err)
	}
}

// --config names another file, whose directory has to be there.
func TestSSHConfigAnotherFile(t *testing.T) {
	home := setupTestHome(t)
	fakeSelf(t)
	file := filepath.Join(home, "mine")
	if _, _, errOut, err := sp(t, "", "ssh-config", "--install", "--config", file); err != nil || !strings.Contains(errOut, file+": written") {
		t.Errorf("%v: %s", err, errOut)
	}
	if b, _ := os.ReadFile(file); !strings.HasPrefix(string(b), sshBlockStart) {
		t.Errorf("wrote %q", b)
	}
	if _, err := os.Lstat(filepath.Join(home, ".ssh", "config")); err == nil {
		t.Error("~/.ssh/config was written too")
	}
	if _, _, _, err := sp(t, "", "ssh-config", "--install", "--config", filepath.Join(home, "none", "config")); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("a directory that isn't there: %v", err)
	}
}

// An editor doesn't see the URL of this shell either.
func TestSSHConfigWarnsAboutTheURL(t *testing.T) {
	setupTestHome(t)
	fakeSelf(t)
	t.Setenv("SAFEPIT_URL", "https://sp.example")
	if _, _, errOut, err := sp(t, "", "ssh-config"); err != nil || !strings.Contains(errOut, "only in SAFEPIT_URL") || !strings.Contains(errOut, "no API key is saved") {
		t.Errorf("%v: %s", err, errOut)
	}
}

// The path in the block is that of the link in PATH, which outlives an upgrade.
func TestSSHSelfPathIsTheLinkInPath(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "sp-of-the-test")
	if err := os.Symlink(self, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	old := os.Args[0]
	defer func() { os.Args[0] = old }()
	for arg, want := range map[string]string{"sp-of-the-test": link, "sp-not-in-path": self} {
		os.Args[0] = arg
		if got, err := sshSelfPath(); err != nil || got != want {
			t.Errorf("%s: %s, %v, want %s", arg, got, err, want)
		}
	}
}

// --ssh lets in only what is a public key.
func TestTunnelKeysThatCannotBeUsed(t *testing.T) {
	a := useServer(t, nil)
	dir := t.TempDir()
	for f, text := range map[string]string{"bad.pub": "not a key", "locked": "-----BEGIN nothing", "pub/x": ""} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, f), text, 0o600)
	}
	for f, want := range map[string]string{"bad": "bad.pub is not a public key", "locked": "put it beside it as", "pub": "is a directory", "none": "no SSH key at"} {
		if _, out, _, err := sp(t, "", "tunnel", "--ssh", "--identity", filepath.Join(dir, f), "sb1", "22"); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("%s: %q, %v, want %q", f, out, err, want)
		}
	}
	if a.asked("POST /v1/sandboxes/sb1/exec") {
		t.Error("the sandbox was asked to start SSH")
	}
}

// Why the SSH server of a sandbox did not start.
func TestTunnelSSHServerThatDoesNotStart(t *testing.T) {
	a := useServer(t, map[string]string{})
	key := filepath.Join(t.TempDir(), "k")
	const pub = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"
	writeFile(t, key+".pub", pub+" me\n", 0o600)
	for _, tc := range []struct{ exec, sandbox, want string }{
		{`500 {"error":"no node"}`, ``, "no node"},
		{`200 {"exit_code":127}`, `200 {"id":"sb1","template":"desktop"}`, "was built before SSH support"},
		{`200 {"exit_code":127}`, `200 {"id":"sb1","template":"base"}`, "its template base has no dev-ssh"},
		{`200 {"exit_code":127}`, `404 {"error":"gone"}`, "its template has no dev-ssh"},
		{`200 {"exit_code":-1,"timed_out":true}`, ``, "didn't start within 1m0s"},
		{`200 {"exit_code":3,"stderr":"no host keys\n"}`, ``, "(exit 3): no host keys"},
		{`200 {"exit_code":-1,"error":"killed"}`, ``, "(exit -1): killed"},
	} {
		a.set("POST /v1/sandboxes/sb1/exec", tc.exec)
		a.set("GET /v1/sandboxes/sb1", tc.sandbox)
		if _, out, _, err := sp(t, "", "tunnel", "--ssh", "--identity", key, "sb1.safepit", "22"); err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
			t.Errorf("%s: %q, %v, want %q", tc.exec, out, err, tc.want)
		}
		if got := a.body("POST /v1/sandboxes/sb1/exec"); !strings.Contains(got, pub) || strings.Contains(got, " me") {
			t.Errorf("sent %s", got)
		}
	}
}

// A port of this computer that is taken is said before the sandbox is woken.
func TestTunnelListenOnATakenPort(t *testing.T) {
	a := useServer(t, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, _, _, err := sp(t, "", "tunnel", "--listen", ln.Addr().String(), "sb1", "22"); err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Errorf("a taken port: %v", err)
	}
	if a.asked("POST /v1/sandboxes/sb1/wake") {
		t.Error("the sandbox was woken")
	}
}

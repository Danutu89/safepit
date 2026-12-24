//go:build linux || darwin

package codingagent

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// devSSH is the real dev-ssh and dev-sshd_config, run as the current user
// instead of dev, in a temporary directory and on a port of its own. Only the
// constants differ. macOS has no /proc and no GNU mv: there two small commands
// stand in for them, with the listener that lsof finds.
type devSSH struct {
	t                       *testing.T
	dir, script, key, shims string
	user, port              string
	mu                      sync.Mutex // in place of the flock of start, which needs root
}

func newDevSSH(t *testing.T, sshdConfig string) *devSSH {
	t.Helper()
	for _, p := range []string{"bash", "ssh", "ssh-keygen", "/usr/sbin/sshd"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip("no " + p)
		}
	}
	if os.Getuid() == 0 {
		t.Skip("as root: sshd runs as an ordinary user here")
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()
	d := &devSSH{t: t, dir: t.TempDir(), user: u.Username, port: port}
	d.script, d.key, d.shims = d.path("dev-ssh"), d.path("key"), d.path("shims")
	for _, sub := range []string{"home", "keys", "run", "shims"} {
		if err := os.Mkdir(d.path(sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	d.copy("dev-ssh", 0o755, "",
		`(?m)^user=dev$`, "user="+d.user,
		`(?m)^port=22$`, "port="+port,
		`(?m)^config=.*$`, "config="+d.path("dev-sshd_config"),
		`(?m)^keydir=.*$`, "keydir="+d.path("keys"),
		`(?m)^rundir=.*$`, "rundir="+d.path("run"),
		`home="\$\(getent [^\n]*`, `home="`+d.path("home")+`"`)
	// The temporary directory's parents may be anyone's, and the user's own
	// ~/.ssh is not the test's to read.
	d.copy("dev-sshd_config", 0o644, "StrictModes no\nLogLevel VERBOSE\n"+sshdConfig,
		`(?m)^Port 22$`, "Port "+port,
		`(?m)^HostKey .*$`, "HostKey "+d.path("keys/ssh_host_ed25519_key"),
		`(?m)^PidFile .*$`, "PidFile "+d.path("run/sshd.pid"),
		`(?m)^AllowUsers dev$`, "AllowUsers "+d.user,
		`(?m)^AuthorizedKeysFile .*$`, "AuthorizedKeysFile "+d.path("home/.ssh/authorized_keys"),
		`(?m)^PermitUserEnvironment yes$`, "PermitUserEnvironment no")
	if runtime.GOOS == "darwin" {
		d.shim("mv", `[ "$1" = -fT ] && shift; exec /bin/mv -f "$@"`)
		d.shim("cat", `case "$1" in
  /proc/net/tcp) lsof -nP -a -iTCP@127.0.0.1:`+port+` -sTCP:LISTEN -Fn | awk '/^n127/ {
    n = split($0, a, ":"); printf "   0: 0100007F:%04X 00000000:0000 0A\n", a[n] }' ;;
  /proc/net/tcp6) exit 1 ;;
  *) exec /bin/cat "$@" ;;
esac`)
	}
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", d.key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v %s", err, out)
	}
	t.Cleanup(func() { _, _ = d.run("stop") })
	return d
}

func (d *devSSH) path(name string) string { return filepath.Join(d.dir, name) }

// copy writes a file of the template to the directory, with each pattern,
// which has to be there exactly once, replaced.
func (d *devSSH) copy(name string, mode os.FileMode, more string, replace ...string) {
	d.t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		d.t.Fatal(err)
	}
	s := string(b)
	for i := 0; i < len(replace); i += 2 {
		re := regexp.MustCompile(replace[i])
		if n := len(re.FindAllString(s, -1)); n != 1 {
			d.t.Fatalf("%s: %q is there %d times, not once", name, replace[i], n)
		}
		s = re.ReplaceAllLiteralString(s, replace[i+1])
	}
	if err := os.WriteFile(d.path(name), []byte(s+more), mode); err != nil {
		d.t.Fatal(err)
	}
}

// shim is a command that the script finds before the system's.
func (d *devSSH) shim(name, body string) {
	d.t.Helper()
	if err := os.WriteFile(filepath.Join(d.shims, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		d.t.Fatal(err)
	}
}

func (d *devSSH) run(command string) (string, error) {
	pub, _ := os.ReadFile(d.key + ".pub")
	cmd := exec.Command("bash", d.script, command)
	cmd.Env = append(os.Environ(), "PATH="+d.shims+":/usr/bin:/bin:/usr/sbin:/sbin")
	cmd.Stdin = strings.NewReader(string(pub))
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// connect is one connection of an editor: `sp tunnel --ssh`, then ssh.
func (d *devSSH) connect() error {
	d.mu.Lock()
	out, err := d.run("start-as-dev")
	d.mu.Unlock()
	if err != nil {
		return fmt.Errorf("dev-ssh: %v: %s", err, out)
	}
	b, err := exec.Command("ssh", "-F", "/dev/null", "-p", d.port, "-i", d.key,
		"-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "GlobalKnownHostsFile=/dev/null",
		d.user+"@127.0.0.1", "true").CombinedOutput()
	if err != nil {
		return fmt.Errorf("ssh: %v: %s", err, b)
	}
	return nil
}

func (d *devSSH) log() string {
	b, _ := os.ReadFile(d.path("run/sshd.log"))
	return string(b)
}

// Since OpenSSH 9.8 sshd holds a connection that ends without authentication
// against its address, and refuses the address after some 20 of them: here
// that is every client. dev-ssh runs before each connection, so it must not
// make any. An older sshd has no penalties, but its log shows them as well.
func TestDevSSHManyConnections(t *testing.T) {
	for _, parallel := range []int{1, 8} {
		t.Run(fmt.Sprintf("%d at a time", parallel), func(t *testing.T) {
			const total = 40
			d := newDevSSH(t, "")
			var (
				wg     sync.WaitGroup
				mu     sync.Mutex
				failed int
				first  error
			)
			slots := make(chan struct{}, parallel)
			for range total {
				slots <- struct{}{}
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-slots }()
					if err := d.connect(); err != nil {
						mu.Lock()
						defer mu.Unlock()
						if failed++; first == nil {
							first = err
						}
					}
				}()
			}
			wg.Wait()
			if failed > 0 {
				t.Errorf("%d of %d connections failed, the first with: %v", failed, total, first)
			}
			log := d.log()
			if n := strings.Count(log, "Connection from "); n != total {
				t.Errorf("sshd saw %d connections, for %d of ssh", n, total)
			}
			if strings.Contains(log, "penalty") {
				t.Error("sshd penalised its clients")
			}
		})
	}
}

// A sshd that died is started again, one that runs is left alone, and a port
// that something else has is an error, found without a connection to it.
func TestDevSSHStartAgain(t *testing.T) {
	d := newDevSSH(t, "")
	pid := func() string {
		b, err := os.ReadFile(d.path("run/sshd.pid"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	start := func() {
		t.Helper()
		if out, err := d.run("start-as-dev"); err != nil {
			t.Fatalf("start: %v: %s", err, out)
		}
	}
	start()
	one := pid() // written once start is back
	start()
	if two := pid(); two != one {
		t.Fatalf("a second start replaced sshd %s with %s", one, two)
	}
	if out, err := d.run("status"); err != nil || !strings.HasPrefix(out, "sshd up") {
		t.Fatalf("status: %v: %s", err, out)
	}
	p, err := strconv.Atoi(one)
	if err != nil {
		t.Fatal(err)
	}
	proc, _ := os.FindProcess(p)
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}
	var ln net.Listener
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if ln, err = net.Listen("tcp", "127.0.0.1:"+d.port); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			c.Close()
			accepted <- struct{}{}
		}
	}()
	if out, err := d.run("status"); err == nil {
		t.Errorf("status with sshd dead and another on its port: %s", out)
	}
	if out, err := d.run("start-as-dev"); err == nil || !strings.Contains(out, "something else listens") {
		t.Errorf("start with another on the port: %v: %s", err, out)
	}
	ln.Close()
	select {
	case <-accepted:
		t.Error("dev-ssh connected to the port")
	case <-time.After(100 * time.Millisecond):
	}
	start()
	if three := pid(); three == one {
		t.Fatal("sshd wasn't started again")
	}
	if err := d.connect(); err != nil {
		t.Fatal(err)
	}
}

// What counts as sshd's port being open, in the kernel's own format.
func TestDevSSHListening(t *testing.T) {
	const (
		head  = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
		zeros = "00000000000000000000000000000000"
	)
	row := func(local, state string) string {
		return "   0: " + local + " 00000000:0000 " + state + " 00000000:00000000 00:00000000 00000000  1000        0 13 1\n"
	}
	d := newDevSSH(t, "")
	p, _ := strconv.Atoi(d.port)
	port := fmt.Sprintf(":%04X", p)
	// sshd's pid is one that lives: this process's.
	if err := os.WriteFile(d.path("run/sshd.pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(d.path("run/sshd.pid")) // or stop would end this process
	d.shim("cat", `case "$1" in
  /proc/net/tcp) exec /bin/cat "`+d.path("tcp")+`" ;;
  /proc/net/tcp6) exec /bin/cat "`+d.path("tcp6")+`" ;;
  *) exec /bin/cat "$@" ;;
esac`)
	many := strings.Repeat(row("0100007F:1F90", "01"), 5000)
	for _, tc := range []struct {
		name, tcp, tcp6 string
		up              bool
	}{
		{"loopback", row("0100007F"+port, "0A"), head, true},
		{"loopback, no IPv6", row("0100007F"+port, "0A"), "", true},
		{"every address", row("00000000"+port, "0A"), head, true},
		{"every address, IPv6", "", head + row(zeros+port, "0A"), true},
		{"loopback, mapped", "", head + row("0000000000000000FFFF00000100007F"+port, "0A"), true},
		{"first of many", row("0100007F"+port, "0A") + many, head, true},
		{"last of many", many + row("0100007F"+port, "0A"), head, true},
		{"nothing", "", head, false},
		{"another port", row("0100007F:0001", "0A"), head, false},
		{"another address", row("0200007F"+port, "0A"), head, false},
		{"IPv6 loopback only", "", head + row("00000000000000000000000001000000"+port, "0A"), false},
		{"a connection, no listener", row("0100007F"+port, "01") + row("0100007F"+port, "06"), head, false},
	} {
		if err := os.WriteFile(d.path("tcp"), []byte(head+tc.tcp), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Remove(d.path("tcp6"))
		if tc.tcp6 != "" {
			if err := os.WriteFile(d.path("tcp6"), []byte(tc.tcp6), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		out, err := d.run("status")
		if want := map[bool]string{true: "sshd up", false: "sshd down"}[tc.up]; !strings.HasPrefix(out, want) || (err == nil) != tc.up {
			t.Errorf("%s: %q %v, want %q", tc.name, out, err, want)
		}
	}
	os.Remove(d.path("tcp"))
	if out, err := d.run("status"); err == nil || !strings.Contains(out, "can't be read") {
		t.Errorf("without a table: %q %v", out, err)
	}
}

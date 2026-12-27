//go:build linux || darwin

package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// shortHome is a home whose cache directory has a path short enough for a socket.
func shortHome(t *testing.T) string {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "sp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv(sshPersistEnv, "")
	return home
}

// realSSH runs an sshd of this user, and makes `ssh vps` reach it. logins counts
// how often someone logged in.
func realSSH(t *testing.T) (logins func() int) {
	t.Helper()
	sshd, err := exec.LookPath("/usr/sbin/sshd")
	if err != nil {
		t.Skip("no sshd here")
	}
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh here")
	}
	if os.Getuid() == 0 {
		// It wants its own user and directory then.
		if _, err := os.Stat("/run/sshd"); err != nil {
			t.Skip("sshd as root needs /run/sshd")
		}
	}
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := shortHome(t)
	for _, name := range []string{"host", "key"} {
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", filepath.Join(dir, name)).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, out)
		}
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	server := write("server", fmt.Sprintf("Port %d\nListenAddress 127.0.0.1\nHostKey %s/host\nAuthorizedKeysFile %s/key.pub\nPidFile none\nStrictModes no\nPasswordAuthentication no\n", port, dir, dir))
	client := write("client", fmt.Sprintf("Host vps\n HostName 127.0.0.1\n Port %d\n User %s\n IdentityFile %s/key\n IdentitiesOnly yes\n UserKnownHostsFile %s/known\n StrictHostKeyChecking no\n BatchMode yes\n", port, me.Username, dir, dir))
	fakeAgents(t, map[string]string{"ssh": "exec " + ssh + " -F " + client + ` "$@"` + "\n"})

	log := &lockedBuffer{}
	cmd := exec.Command(sshd, "-D", "-e", "-f", server)
	cmd.Stderr = log
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if share, _ := newSSHShare("vps"); share != nil {
			_ = exec.Command("ssh", append(share.options(), "-O", "exit", "vps")...).Run()
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if exec.Command("ssh", "vps", "true").Run() == nil {
			break
		}
		if time.Now().After(end) {
			t.Skipf("this user can't run an sshd here: %s", log)
		}
	}
	before := strings.Count(log.String(), "Accepted publickey")
	return func() int { return strings.Count(log.String(), "Accepted publickey") - before }
}

// askThrough gets the page of a gateway through `ssh vps`, on a new connection as
// each command has.
func askThrough(t *testing.T, addr string) (time.Duration, error) {
	t.Helper()
	from := time.Now()
	c, err := dialSSH("vps", addr)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	late := time.AfterFunc(20*time.Second, func() { c.Close() })
	defer late.Stop()
	if _, err := io.WriteString(c, "GET /x HTTP/1.0\r\nHost: x\r\n\r\n"); err != nil {
		return 0, err
	}
	b, err := io.ReadAll(c)
	if err == nil && !strings.HasSuffix(string(b), "page /x") {
		err = fmt.Errorf("answer %q", b)
	}
	return time.Since(from), err
}

func testGateway(t *testing.T) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "page "+r.URL.Path) }))
	t.Cleanup(s.Close)
	return s.Listener.Addr().String()
}

func TestCommandsShareAnSSHConnection(t *testing.T) {
	logins := realSSH(t)
	addr := testGateway(t)
	for i := range 4 {
		took, err := askThrough(t, addr)
		if err != nil {
			t.Fatalf("command %d: %v", i, err)
		}
		t.Logf("command %d: %v", i, took)
	}
	if n := logins(); n != 1 {
		t.Errorf("%d logins for 4 commands", n)
	}

	// An older one is asked first, and is still the same.
	share, _ := newSSHShare("vps")
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(share.socket, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := askThrough(t, addr); err != nil {
		t.Fatal(err)
	}
	if n := logins(); n != 1 {
		t.Errorf("%d logins after a pause", n)
	}
	if used, ok := share.used(); !ok || time.Since(used) > 10*time.Second {
		t.Errorf("its last use was not noted: %v %v", used, ok)
	}

	// Each on its own when the user wants that.
	t.Setenv(sshPersistEnv, "0")
	for range 2 {
		if _, err := askThrough(t, addr); err != nil {
			t.Fatal(err)
		}
	}
	if n := logins(); n != 3 {
		t.Errorf("%d logins with %s=0, want 3", n, sshPersistEnv)
	}
}

// An answer in several small parts must not wait for delayed acknowledgements,
// which take 40 ms on Linux.
func TestSharedSSHConnectionSendsAtOnce(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the time is Linux's")
	}
	realSSH(t)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for range 4 {
			io.WriteString(w, "part\n")
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
		io.WriteString(w, "page "+r.URL.Path)
	}))
	t.Cleanup(s.Close)
	var took []time.Duration
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		d, err := askThrough(t, s.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if took = append(took, d); d < 35*time.Millisecond {
			return
		}
	}
	t.Errorf("no answer in less than 35ms: %v", took)
}

// A connection that lost its network answers nothing and says nothing.
func TestDeadSharedSSHConnectionIsReplaced(t *testing.T) {
	logins := realSSH(t)
	addr := testGateway(t)
	if _, err := askThrough(t, addr); err != nil {
		t.Fatal(err)
	}
	share, _ := newSSHShare("vps")
	out, err := exec.Command("ssh", append(share.options(), "-O", "check", "vps")...).CombinedOutput()
	m := regexp.MustCompile(`pid=(\d+)`).FindSubmatch(out)
	if err != nil || m == nil {
		t.Fatalf("no shared connection: %v %s", err, out)
	}
	pid, _ := strconv.Atoi(string(m[1]))
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(share.socket, old, old); err != nil {
		t.Fatal(err)
	}
	took, err := askThrough(t, addr)
	if err != nil {
		t.Fatalf("after %v: %v", took, err)
	}
	if took > sshShareAnswer+5*time.Second {
		t.Errorf("it took %v", took)
	}
	if _, err := askThrough(t, addr); err != nil {
		t.Fatal(err)
	}
	if n := logins(); n != 2 {
		t.Errorf("%d logins, want 2: the first, and one in place of it for both", n)
	}
}

func TestSSHSocketWithoutItsSSH(t *testing.T) {
	logins := realSSH(t)
	addr := testGateway(t)
	share, err := newSSHShare("vps")
	if share == nil || err != nil {
		t.Fatalf("no share: %v", err)
	}
	ln, err := net.Listen("unix", share.socket)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	for range 2 {
		if _, err := askThrough(t, addr); err != nil {
			t.Fatal(err)
		}
	}
	if n := logins(); n != 1 {
		t.Errorf("%d logins, want 1", n)
	}
}

func TestSSHShareLeavesTheUsersAlone(t *testing.T) {
	shortHome(t)
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("FAKE_LOG", log)
	fake := func(controlPath string) {
		fakeAgents(t, map[string]string{"ssh": `echo "$@" >> "$FAKE_LOG"
case " $* " in *" -G "*) echo "user me"; ` + controlPath + ` ;; esac
`})
	}
	calls := func() string {
		c, err := dialSSH("vps", "localhost:1")
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, c)
		c.Close()
		b, _ := os.ReadFile(log)
		os.Remove(log)
		return string(b)
	}
	fake(`echo "controlpath /home/me/.ssh/cm-1"`)
	if got := calls(); strings.Contains(got, "Control") || !strings.Contains(got, "-W localhost:1") {
		t.Errorf("the user shares connections already, and sp ran:\n%s", got)
	}
	fake(`:`)
	if got := calls(); !strings.Contains(got, "ControlPersist=600") {
		t.Errorf("sp ran:\n%s", got)
	}
	t.Setenv(sshPersistEnv, "90s")
	if got := calls(); !strings.Contains(got, "ControlPersist=90") {
		t.Errorf("for 90s, sp ran:\n%s", got)
	}
	t.Setenv(sshPersistEnv, "0")
	if got := calls(); strings.Contains(got, "Control") || strings.Contains(got, "-G") {
		t.Errorf("without sharing, sp ran:\n%s", got)
	}
}

func TestSSHShareSocket(t *testing.T) {
	home := shortHome(t)
	share := func() *sshShare {
		t.Helper()
		s, err := newSSHShare("vps")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a := share()
	if a == nil {
		t.Fatal("no share")
	}
	dir := filepath.Dir(a.socket)
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("%s: %v %v", dir, st, err)
	}
	if b, _ := newSSHShare("other"); b == nil || b.socket == a.socket {
		t.Error("two servers have one socket")
	}
	// The name may mean another server after a change of the configuration.
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("Host vps\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b := share(); b == nil || b.socket == a.socket {
		t.Error("the socket is the same after a change of ~/.ssh/config")
	}

	// Where others could open the socket, or ssh could not make it.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if share() != nil {
		t.Error("a socket in a directory open to others")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{strings.Repeat("x", 80), "a b", "50%h"} {
		t.Setenv("HOME", filepath.Join(home, sub))
		if s := share(); s != nil {
			t.Errorf("a socket at %q", s.socket)
		}
	}
	for _, bad := range []string{"x", "-1m", "5", "10ms"} {
		t.Setenv(sshPersistEnv, bad)
		if _, err := newSSHShare("vps"); err == nil || !strings.Contains(err.Error(), sshPersistEnv) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

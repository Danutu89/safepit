//go:build linux || darwin

// Package scripts holds only the random tests of install.sh; the scenarios
// written by hand are in test-install.sh.
package scripts

import (
	"bytes"
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	joinToken = "t0ken-of-the-join"
	password  = "pa55word"
)

// tools are the commands install.sh runs. Each one goes through wrapper.
var tools = []string{
	"awk", "cat", "chmod", "cp", "curl", "dirname", "id", "ls", "mkdir", "mktemp",
	"mv", "rm", "sed", "sha256sum", "shasum", "sleep", "systemctl", "tail", "tr", "uname",
}

// wrapper records the arguments and, at call number SIGNAL_AT, signals the
// installer before or after the real command.
const wrapper = `#!/bin/sh
name=${0##*/}
n=0
read -r n < "$STATE/count" 2>/dev/null
n=$((n + 1))
echo "$n" > "$STATE/count"
printf '%s %s\n' "$name" "$*" >> "$STATE/args"
if [ "$n" = "$SIGNAL_AT" ] && [ "$SIGNAL_WHEN" = before ]; then kill "-$SIGNAL" "$SIGNAL_PID"; fi
case "$name $1" in
  "uname -s") echo Linux ;;
  "uname -m") echo x86_64 ;;
  sleep*) ;;
  "systemctl enable") : > "$STATE/active.${3:-$2}" ;;
  "systemctl is-active") [ -e "$STATE/active.$3" ] ;;
  systemctl*) ;;
  *) PATH=$REAL_PATH "$name" "$@" ;;
esac
rc=$?
if [ "$n" = "$SIGNAL_AT" ] && [ "$SIGNAL_WHEN" = after ]; then kill "-$SIGNAL" "$SIGNAL_PID"; fi
exit "$rc"
`

// The binaries call a wrapped command, so a signal can arrive while they run.
const (
	oldBinary = "#!/bin/sh\nuname -s >/dev/null\necho Safepit old\n"
	newBinary = "#!/bin/sh\nuname -s >/dev/null\necho Safepit new\n"
)

const systemPath = "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

func fakeTools(t *testing.T) string {
	t.Helper()
	if os.Getenv("SAFEPIT_INSTALL_ROOT") != "" || os.Getenv("SAFEPIT_DOWNLOAD_URL") != "" {
		t.Skip("the environment already configures the installer")
	}
	dir := t.TempDir()
	for _, name := range tools {
		if _, err := exec.LookPath(name); err != nil && name != "systemctl" {
			if name == "curl" {
				t.Skip("curl is not installed")
			}
			continue // sha256sum or shasum
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func shell() string {
	if sh := os.Getenv("SAFEPIT_TEST_SH"); sh != "" {
		return sh
	}
	return "sh"
}

// FuzzInstallURL: plain http never leaves this machine, and nothing that
// stands where a URL carries secrets is printed.
func FuzzInstallURL(f *testing.F) {
	for _, s := range [][3]string{
		{"https://me:", "", "@127.0.0.1:1/r"},
		{"http://localhost:", "", "@safepit.example.com"},
		{"http://127.0.0.1:80@", ".example.com", ""},
		{"http://[::1]:1/", "", ""},
		{"https://127.0.0.1:1/r?key=", "", "&x"},
		{"https://me:p?", "", "@127.0.0.1:1"},
		{"http://localhost:80\\@", "", ""},
		{"http://localhost#@", "", ""},
		{"http://localhost#@", "", "%"},
		{"http://localhost/", "", "%"},
		{"http://safepit.example.com/", "", "%"},
		{"https://", "\n", "@h"},
		{"HTTP://", "", "/"},
		{"file:///", "", "@x"},
		{"file://me:", "", "@safepit.example.com/r"},
	} {
		f.Add(s[0], s[1], s[2])
	}
	f.Fuzz(func(t *testing.T, before, between, after string) {
		raw := before + password + between + after
		if strings.Contains(raw, "\x00") || len(raw) > 4096 {
			t.Skip("cannot be an environment variable")
		}
		dir := t.TempDir()
		log := filepath.Join(dir, "log")
		// This curl only says where it was sent.
		curl := "#!/bin/sh\nfor a; do :; done\nprintf '%s' \"$a\" > \"$LOG\"\nexit 7\n"
		for name, body := range map[string]string{
			"curl":  curl,
			"uname": "#!/bin/sh\n[ \"$1\" = -m ] && echo x86_64 || echo Linux\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		run := func(base string, args ...string) (string, *url.URL) {
			os.Remove(log)
			c := exec.Command(shell(), append([]string{"install.sh"}, args...)...)
			c.Env = []string{
				"PATH=" + dir + ":" + systemPath, "LOG=" + log, "TMPDIR=" + dir,
				"SAFEPIT_INSTALL_ROOT=" + filepath.Join(dir, "root"),
				"SAFEPIT_DOWNLOAD_URL=" + base, "SAFEPIT_JOIN_TOKEN=" + joinToken,
			}
			out, err := c.CombinedOutput()
			if err == nil || c.ProcessState.ExitCode() != 1 {
				t.Fatalf("%q %q: %v, want exit 1\n%s", base, args, err, out)
			}
			sent, err := os.ReadFile(log)
			if err != nil {
				return string(out), nil
			}
			u, err := url.Parse(string(sent))
			if err != nil {
				// curl accepts more than url.Parse after the host, such as a
				// lone %. The host ends at the first of these characters.
				scheme, rest, _ := strings.Cut(string(sent), "://")
				if i := strings.IndexAny(rest, "/?#"); i >= 0 {
					rest = rest[:i]
				}
				u, err = url.Parse(scheme + "://" + rest)
			}
			if err != nil {
				u = &url.URL{Scheme: strings.ToLower(strings.Split(string(sent), ":")[0])}
			}
			return string(out), u
		}

		at := strings.Index(raw, password)
		scheme := strings.Index(raw, "://")
		secret := strings.Contains(raw[at:], "@") || scheme >= 0 && scheme < at && strings.ContainsAny(raw[scheme:at], "?#")
		loopback := func(u *url.URL) bool {
			return slices.Contains([]string{"127.0.0.1", "localhost", "::1"}, u.Hostname())
		}

		out, u := run(raw)
		if u != nil && u.Scheme != "https" && (u.Scheme != "http" || !loopback(u)) {
			t.Fatalf("SAFEPIT_DOWNLOAD_URL=%q was fetched from %q", raw, u)
		}
		if secret && strings.Contains(out, password) {
			t.Fatalf("SAFEPIT_DOWNLOAD_URL=%q is printed:\n%s", raw, out)
		}

		out, u = run("https://127.0.0.1:1", "--join", raw)
		if strings.Contains(out, password) || strings.Contains(out, joinToken) {
			t.Fatalf("--join %q is printed:\n%s", raw, out)
		}
		if u != nil { // accepted
			j, err := url.Parse(raw)
			if err == nil && (j.User != nil || j.RawQuery != "" || j.Fragment != "" || j.Scheme != "https" && !loopback(j)) {
				t.Fatalf("--join %q was accepted", raw)
			}
		}

		out, _ = run("https://127.0.0.1:1", "--x="+raw)
		if strings.Contains(out, password) {
			t.Fatalf("an unknown argument is printed:\n%s", out)
		}
	})
}

// release serves the files of one scenario; fault changes one of them.
type release struct {
	files map[string][]byte
	bad   string // file name
	fault string
	cut   int
}

var faults = []string{"", "", "cut", "short", "corrupt", "empty", "missing", "error", "http"}

func (r *release) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	name := filepath.Base(req.URL.Path)
	body, ok := r.files[name]
	if !ok {
		http.NotFound(w, req)
		return
	}
	if name != r.bad {
		w.Write(body)
		return
	}
	cut := r.cut % len(body)
	switch r.fault {
	case "cut": // the connection ends before what was announced
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.Write(body[:cut])
	case "short": // a proxy that kept half of it
		w.Write(body[:cut])
	case "corrupt":
		body = bytes.Clone(body)
		body[cut] ^= 1
		w.Write(body)
	case "empty":
	case "missing":
		http.NotFound(w, req)
	case "error":
		w.WriteHeader(http.StatusBadGateway)
		w.Write(body)
	case "http":
		http.Redirect(w, req, "http://127.0.0.1:1/"+name, http.StatusFound)
	default:
		w.Write(body)
	}
}

func newRelease(t *testing.T) *release {
	t.Helper()
	r := &release{files: map[string][]byte{"safepit-linux-amd64": []byte(newBinary)}}
	for _, unit := range []string{"safepit-server.service", "safepit-node.service", "safepit-gateway@.service"} {
		b, err := os.ReadFile(filepath.Join("..", "deploy", "systemd", unit))
		if err != nil {
			t.Fatal(err)
		}
		r.files[unit] = b
	}
	var sums strings.Builder
	for name, b := range r.files {
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(b), name)
	}
	r.files["SHA256SUMS"] = []byte(sums.String())
	return r
}

// FuzzInstallInterrupted runs the installer against a release that may be
// broken and stops it at a random command. The files in place are always whole
// ones, secrets stay out of sight, and running it again finishes the job.
func FuzzInstallInterrupted(f *testing.F) {
	for _, seed := range []uint64{0, 3, 5} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		t.Parallel()
		rnd := rand.New(rand.NewPCG(seed, 0))
		pick := func(l []string) string { return l[rnd.IntN(len(l))] }
		mode := pick([]string{"", "server", "join", "join"})
		installed := rnd.IntN(2) == 0
		rel := newRelease(t)
		rel.bad = pick([]string{"safepit-linux-amd64", "SHA256SUMS", "safepit-server.service", "safepit-node.service"})
		rel.fault, rel.cut = pick(faults), rnd.IntN(1<<20)
		signal, when := pick([]string{"TERM", "INT", "HUP", "KILL"}), pick([]string{"before", "after"})
		at, group := rnd.IntN(110), rnd.IntN(2) == 0
		scenario := fmt.Sprintf("mode=%q installed=%v %s of %s (cut %d), %s %s command %d, group=%v",
			mode, installed, rel.fault, rel.bad, rel.cut, signal, when, at, group)

		bin := fakeTools(t)
		dir := t.TempDir()
		root, tmp, state := filepath.Join(dir, "root"), filepath.Join(dir, "tmp"), filepath.Join(dir, "state")
		write := func(p, body string, mode fs.FileMode) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), mode); err != nil {
				t.Fatal(err)
			}
		}
		for _, d := range []string{tmp, state, filepath.Join(root, "run/systemd/system")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		var mu sync.Mutex
		var current http.Handler = rel
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			h := current
			mu.Unlock()
			h.ServeHTTP(w, r)
		}))
		srv.Config.ErrorLog = nil
		srv.StartTLS()
		defer srv.Close()
		ca := filepath.Join(dir, "ca.pem")
		write(ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})), 0o644)
		base := strings.Replace(srv.URL, "https://", "https://me:"+password+"@", 1) + "/r"

		spBin := filepath.Join(root, "usr/local/bin/sp")
		etc, units := filepath.Join(root, "etc/safepit"), filepath.Join(root, "etc/systemd/system")
		envs, unitNames, data := []string{}, []string{}, ""
		switch mode {
		case "server":
			envs, data = []string{"server.env", "gateway.env"}, "var/lib/safepit"
			unitNames = []string{"safepit-server.service", "safepit-gateway@.service"}
		case "join":
			envs, unitNames, data = []string{"node.env"}, []string{"safepit-node.service"}, "var/lib/safepit-node"
		}
		const kept = "SAFEPIT_RUNTIME=local\n# mine\n"
		if installed {
			write(spBin, oldBinary, 0o755)
			for _, e := range envs {
				write(filepath.Join(etc, e), kept, 0o600)
			}
			if err := os.MkdirAll(etc, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(etc, 0o700); err != nil {
				t.Fatal(err)
			}
		}

		run := func(signalAt int) (int, string) {
			t.Helper()
			for _, name := range []string{"count", "args"} {
				os.Remove(filepath.Join(state, name))
			}
			write(filepath.Join(state, "count"), "0\n", 0o644)
			target := "$$"
			if group { // like Ctrl-C: the running command gets it too
				target = "-$$"
			}
			args := []string{"-c", "export SIGNAL_PID=" + target + `; exec "$0" install.sh "$@"`, shell()}
			switch mode {
			case "server":
				args = append(args, "--server")
			case "join":
				args = append(args, "--join", "https://safepit.example.com")
			}
			c := exec.Command("sh", args...)
			c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			c.WaitDelay = 10 * time.Second
			c.Env = []string{
				"PATH=" + bin + ":" + systemPath, "REAL_PATH=" + systemPath, "HOME=" + dir,
				"STATE=" + state, "TMPDIR=" + tmp, "CURL_CA_BUNDLE=" + ca,
				"SIGNAL_AT=" + fmt.Sprint(signalAt), "SIGNAL_WHEN=" + when, "SIGNAL=" + signal,
				"SAFEPIT_INSTALL_ROOT=" + root, "SAFEPIT_DOWNLOAD_URL=" + base,
			}
			if mode == "join" {
				c.Env = append(c.Env, "SAFEPIT_JOIN_TOKEN="+joinToken)
			}
			out, _ := c.CombinedOutput()
			return c.ProcessState.ExitCode(), string(out)
		}

		// check looks at what a run left behind.
		check := func(step string, code int, out string, killed bool) {
			t.Helper()
			fail := func(format string, args ...any) {
				t.Helper()
				t.Fatalf("seed %d (%s), %s run: %s\nexit %d\n%s", seed, scenario, step, fmt.Sprintf(format, args...), code, out)
			}
			// curl is given the URL, everything else has no use for it.
			argv, _ := os.ReadFile(filepath.Join(state, "args"))
			for _, line := range strings.Split(string(argv), "\n") {
				if strings.Contains(line, joinToken) || strings.Contains(line, password) && !strings.HasPrefix(line, "curl ") {
					fail("a secret is an argument of %q", line)
				}
			}
			if strings.Contains(out, joinToken) || strings.Contains(out, password) {
				fail("a secret is printed")
			}
			got, err := os.ReadFile(spBin)
			switch {
			case err != nil && (installed || code == 0):
				fail("no binary: %v", err)
			case err == nil && string(got) != newBinary && (string(got) != oldBinary || !installed || code == 0):
				fail("the binary in place is %q", got)
			}
			if st, err := os.Stat(spBin); err == nil && st.Mode().Perm() != 0o755 {
				fail("the binary has mode %v", st.Mode())
			}
			for _, e := range envs {
				p := filepath.Join(etc, e)
				b, err := os.ReadFile(p)
				if err != nil {
					if installed || code == 0 {
						fail("%v", err)
					}
					continue
				}
				if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
					fail("%s has mode %v", e, st.Mode())
				}
				if installed && string(b) != kept {
					fail("%s was changed to %q", e, b)
				}
				last := map[string]string{"node.env": "SAFEPIT_EXTRA_ARGS=\n", "server.env": "# SAFEPIT_CLUSTER_SECRET=", "gateway.env": "# SAFEPIT_JOIN_TOKEN="}[e]
				if !installed && (!strings.HasSuffix(string(b), last) || e == "node.env" && !strings.Contains(string(b), "\nSAFEPIT_JOIN_TOKEN="+joinToken+"\n")) {
					fail("%s is not whole: %q", e, b)
				}
			}
			for _, u := range unitNames {
				b, err := os.ReadFile(filepath.Join(units, u))
				if err != nil && code == 0 || err == nil && !bytes.Equal(b, rel.files[u]) {
					fail("unit %s: %q (%v)", u, b, err)
				}
			}
			if code == 0 && mode != "" {
				for _, d := range []string{etc, filepath.Join(root, data)} {
					if st, err := os.Stat(d); err != nil || st.Mode().Perm() != 0o700 {
						fail("%s: %v (%v), want mode 0700", d, st.Mode(), err)
					}
				}
			}
			for _, top := range []string{root, tmp} {
				filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
					if err != nil || p == top {
						return err
					}
					if !killed && (top == tmp || strings.Contains(d.Name(), ".tmp.")) {
						fail("left behind: %s", p)
					}
					// Nobody can clean up after SIGKILL, but what is left is private.
					if d.Type().IsRegular() {
						b, _ := os.ReadFile(p)
						if st, _ := d.Info(); bytes.Contains(b, []byte(joinToken)) && st.Mode().Perm()&0o077 != 0 {
							fail("%s holds the token with mode %v", p, st.Mode())
						}
					}
					return nil
				})
			}
		}

		code, out := run(at)
		check("first", code, out, signal == "KILL")

		mu.Lock()
		current = newRelease(t)
		mu.Unlock()
		if code, out = run(-1); code != 0 {
			t.Fatalf("seed %d (%s): running it again fails: exit %d\n%s", seed, scenario, code, out)
		}
		check("second", code, out, signal == "KILL")
	})
}

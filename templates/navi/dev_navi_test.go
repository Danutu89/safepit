//go:build linux || darwin

// Package navi holds the tests of the template's scripts; the image itself is
// checked by scripts/navi-probe when one exists. The runner is replaced by a
// stub in a temporary directory: no Navi account or network is needed.
package navi

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type naviFixture struct {
	dir, bin, home, state string
	bash                  string
}

func newNaviFixture(t *testing.T) *naviFixture {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("dev-navi switches to dev when run as root; run this test unprivileged")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	f := &naviFixture{dir: t.TempDir(), bash: bash}
	f.bin = filepath.Join(f.dir, "bin")
	f.home = filepath.Join(f.dir, "home")
	f.state = filepath.Join(f.dir, "state")
	for _, d := range []string{f.bin, f.home, f.state} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub := `#!/bin/sh
state="$FAKE_STATE"
case "${1:-}" in
  pair)
    printf '%s\n' "${2:-}" > "$state/pair.relay"
    printf '%s\n' "${3:-}" > "$state/pair.code"
    printf '%s\n' pair >> "$state/calls"
    if [ "${FAKE_PAIR_FAIL:-0}" = 1 ]; then
      printf 'cannot pair with %s\n' "${3:-}" >&2
      exit 1
    fi
    ;;
  *)
    printf '%s\n' runner >> "$state/calls"
    echo "$$" > "$NAVI_HOME/runner.pid" # as the real one does
    printf '%s\n' "${NAVI_RUNNER_NAME:-}" > "$state/runner.name"
    printf '%s\n' "${NAVI_HOME:-}" > "$state/runner.navi-home"
    printf '%s\n' "${DISPLAY:-}" > "$state/runner.display"
    if [ -n "${NAVI_PAIR_CODE:-}" ]; then echo leaked > "$state/leaked-pair-code"; fi
    trap 'exit 0' TERM INT
    trap 'echo usr2 >> "$state/calls"; exit 0' USR2
    while true; do sleep 0.1; done
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(f.bin, "navi-runner"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.run(t, nil, "stop")
	})
	return f
}

func (f *naviFixture) run(t *testing.T, extra map[string]string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(f.bash, append([]string{"dev-navi"}, args...)...)
	env := []string{
		"PATH=" + f.bin + ":/usr/bin:/bin:/usr/local/bin",
		"HOME=" + f.home,
		"FAKE_STATE=" + f.state,
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (f *naviFixture) read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (f *naviFixture) waitRead(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil && string(b) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: got %q (%v), want %q", filepath.Base(path), b, err, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *naviFixture) waitEmpty(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		st, err := os.Stat(path)
		if err == nil && st.Size() == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not emptied: %v, %v", filepath.Base(path), st, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDevNaviPairsStartsAndStops(t *testing.T) {
	f := newNaviFixture(t)
	const code = "SECRET-PAIR-CODE-xyz"
	env := map[string]string{"SAFEPIT_SANDBOX_ID": "sb-one", "NAVI_PAIR_CODE": code}
	out, err := f.run(t, env, "start")
	if err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	if strings.Contains(out, code) {
		t.Fatalf("start printed the pair code: %s", out)
	}
	if got := f.read(t, filepath.Join(f.state, "pair.code")); got != code+"\n" {
		t.Fatalf("pair code argument: %q", got)
	}
	if got := f.read(t, filepath.Join(f.state, "pair.relay")); got != "https://navi.navitech.cloud\n" {
		t.Fatalf("pair relay argument: %q", got)
	}
	naviHome := filepath.Join(f.home, ".navi")
	if got := f.read(t, filepath.Join(naviHome, ".safepit-sandbox-id")); got != "sb-one\n" {
		t.Fatalf("recorded sandbox id: %q", got)
	}
	f.waitRead(t, filepath.Join(f.state, "runner.name"), "safepit-sb-one\n")
	if got := f.read(t, filepath.Join(f.state, "runner.navi-home")); got != naviHome+"\n" {
		t.Fatalf("runner NAVI_HOME: %q", got)
	}
	if _, err := os.Stat(filepath.Join(f.state, "leaked-pair-code")); err == nil {
		t.Fatal("navi-runner received NAVI_PAIR_CODE in its environment")
	}
	logPath := filepath.Join(naviHome, "runner.log")
	if b, err := os.ReadFile(logPath); err == nil && strings.Contains(string(b), code) {
		t.Fatalf("runner log contains the pair code: %s", b)
	}

	// A second start while the runner is up is idempotent and does not pair
	// again, even when the pair code is still in the environment.
	env["NAVI_PAIR_CODE"] = "SECOND-CODE-SHOULD-NOT-PAIR"
	out, err = f.run(t, env, "start")
	if err != nil || !strings.Contains(out, "already running") {
		t.Fatalf("second start: %v: %s", err, out)
	}
	if got := f.read(t, filepath.Join(f.state, "pair.code")); got != code+"\n" {
		t.Fatalf("second start paired again: %q", got)
	}
	if out, err := f.run(t, nil, "status"); err != nil || !strings.Contains(out, "navi up") {
		t.Fatalf("status: %v: %s", err, out)
	}
	if out, err := f.run(t, nil, "logs", "20"); err != nil || strings.Contains(out, code) {
		t.Fatalf("logs: %v: %s", err, out)
	}
	if out, err := f.run(t, nil, "stop"); err != nil {
		t.Fatalf("stop: %v: %s", err, out)
	}
	calls := f.read(t, filepath.Join(f.state, "calls"))
	time.Sleep(1500 * time.Millisecond) // a supervisor left behind restarts it after 1 s
	if got := f.read(t, filepath.Join(f.state, "calls")); got != calls {
		t.Fatalf("the runner came back after stop: %q", got)
	}
	if out, err := f.run(t, nil, "status"); err == nil || !strings.Contains(out, "navi down") {
		t.Fatalf("status after stop: %v: %s", err, out)
	}
}

func TestDevNaviKeepsCustomRunnerName(t *testing.T) {
	f := newNaviFixture(t)
	env := map[string]string{
		"SAFEPIT_SANDBOX_ID": "sb-two",
		"NAVI_PAIR_CODE":     "CODE-CUSTOM-NAME",
		"NAVI_RUNNER_NAME":   "my-runner",
		"NAVI_RELAY":         "https://relay.example.test",
	}
	if out, err := f.run(t, env, "start"); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	f.waitRead(t, filepath.Join(f.state, "runner.name"), "my-runner\n")
	if got := f.read(t, filepath.Join(f.state, "pair.relay")); got != "https://relay.example.test\n" {
		t.Fatalf("custom relay: %q", got)
	}
}

func TestDevNaviPairFailureDoesNotPrintTheCode(t *testing.T) {
	f := newNaviFixture(t)
	const code = "FAIL-SECRET-CODE-999"
	env := map[string]string{
		"SAFEPIT_SANDBOX_ID": "sb-fail",
		"NAVI_PAIR_CODE":     code,
		"FAKE_PAIR_FAIL":     "1",
	}
	out, err := f.run(t, env, "start")
	if err == nil {
		t.Fatalf("start succeeded although pairing failed: %s", out)
	}
	if strings.Contains(out, code) {
		t.Fatalf("pair failure printed the code: %s", out)
	}
	if !strings.Contains(out, "[redacted]") {
		t.Fatalf("pair failure was not shown: %s", out)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".navi", ".safepit-sandbox-id")); err == nil {
		t.Fatal("marker written after a failed pairing")
	}
}

func TestDevNaviNotPairedIsCleanNoOp(t *testing.T) {
	f := newNaviFixture(t)
	out, err := f.run(t, map[string]string{"SAFEPIT_SANDBOX_ID": "sb-none"}, "start")
	if err != nil {
		t.Fatalf("start without pairing: %v: %s", err, out)
	}
	if !strings.Contains(out, "not paired") || !strings.Contains(out, "NAVI_PAIR_CODE") {
		t.Fatalf("no helpful message: %s", out)
	}
	for _, name := range []string{"pair.code", "runner.name", "calls"} {
		if _, err := os.Stat(filepath.Join(f.state, name)); err == nil {
			t.Errorf("runner was invoked (%s)", name)
		}
	}
	if _, err := os.Stat(filepath.Join(f.home, ".navi", ".safepit-sandbox-id")); err == nil {
		t.Error("marker written without pairing")
	}
}

func TestDevNaviForkRefusesOldPairingAndRepairsWithFreshCode(t *testing.T) {
	f := newNaviFixture(t)
	const oldCode = "OLD-PAIR-CODE-111"
	env := map[string]string{"SAFEPIT_SANDBOX_ID": "sb-old", "NAVI_PAIR_CODE": oldCode}
	if out, err := f.run(t, env, "start"); err != nil {
		t.Fatalf("old start: %v: %s", err, out)
	}
	f.waitRead(t, filepath.Join(f.state, "runner.name"), "safepit-sb-old\n")
	naviHome := filepath.Join(f.home, ".navi")
	if err := os.WriteFile(filepath.Join(naviHome, "config.json"), []byte(`{"old":"pairing"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A fork: another sandbox ID, no fresh pair code. The old runner stops,
	// the old pairing files are wiped, and no runner starts with old creds.
	forkEnv := map[string]string{"SAFEPIT_SANDBOX_ID": "sb-fork"}
	out, err := f.run(t, forkEnv, "start")
	if err != nil {
		t.Fatalf("fork start without code: %v: %s", err, out)
	}
	if !strings.Contains(out, "refusing") || !strings.Contains(out, "sb-old") || !strings.Contains(out, "sb-fork") {
		t.Fatalf("fork refusal message: %s", out)
	}
	if out, err := f.run(t, nil, "status"); err == nil || !strings.Contains(out, "navi down") {
		t.Fatalf("old runner still up after fork refusal: %v: %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(naviHome, "config.json")); err == nil {
		t.Error("old pairing config survived the fork refusal")
	}
	if _, err := os.Stat(filepath.Join(f.state, "pair.code")); err != nil || f.read(t, filepath.Join(f.state, "pair.code")) != oldCode+"\n" {
		t.Error("fork refusal paired without a code")
	}
	// Still the old runner name recorded, not a new runner.
	if got := f.read(t, filepath.Join(f.state, "runner.name")); got != "safepit-sb-old\n" {
		t.Errorf("runner name changed by refused start: %q", got)
	}

	// With a fresh pair code the fork pairs cleanly and starts with its own name.
	const newCode = "NEW-PAIR-CODE-222"
	forkEnv["NAVI_PAIR_CODE"] = newCode
	out, err = f.run(t, forkEnv, "start")
	if err != nil {
		t.Fatalf("fork start with code: %v: %s", err, out)
	}
	if strings.Contains(out, newCode) || strings.Contains(out, oldCode) {
		t.Fatalf("fork start printed a pair code: %s", out)
	}
	if got := f.read(t, filepath.Join(f.state, "pair.code")); got != newCode+"\n" {
		t.Fatalf("new pair code: %q", got)
	}
	if got := f.read(t, filepath.Join(naviHome, ".safepit-sandbox-id")); got != "sb-fork\n" {
		t.Fatalf("recorded fork id: %q", got)
	}
	f.waitRead(t, filepath.Join(f.state, "runner.name"), "safepit-sb-fork\n")
	if _, err := os.Stat(filepath.Join(f.state, "leaked-pair-code")); err == nil {
		t.Fatal("navi-runner received NAVI_PAIR_CODE in its environment")
	}
	if b, err := os.ReadFile(filepath.Join(naviHome, "runner.log")); err == nil {
		if strings.Contains(string(b), oldCode) || strings.Contains(string(b), newCode) {
			t.Fatalf("runner log contains a pair code: %s", b)
		}
	}
}

// putWork puts in the Navi home what a runner has there besides its pairing: the
// work of its conversations.
func putWork(t *testing.T, naviHome string) {
	t.Helper()
	for name, text := range map[string]string{"config.json": "pairing", "worktrees/a/main.go": "not pushed"} {
		p := filepath.Join(naviHome, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A runner that was paired by hand has no record of its sandbox. A start without
// a code can't tell whose it is, and leaves everything as it was.
func TestDevNaviLeavesAnUnrecordedPairingAlone(t *testing.T) {
	f := newNaviFixture(t)
	naviHome := filepath.Join(f.home, ".navi")
	putWork(t, naviHome)
	out, err := f.run(t, map[string]string{"SAFEPIT_SANDBOX_ID": "sb-hand"}, "start")
	if err == nil || !strings.Contains(out, ".safepit-sandbox-id") || !strings.Contains(out, "Nothing was changed") {
		t.Fatalf("start: %v: %s", err, out)
	}
	if got := f.read(t, filepath.Join(naviHome, "config.json")); got != "pairing" {
		t.Errorf("pairing: %q", got)
	}
	if got := f.read(t, filepath.Join(naviHome, "worktrees/a/main.go")); got != "not pushed" {
		t.Errorf("work: %q", got)
	}
	if _, err := os.Stat(filepath.Join(f.state, "calls")); err == nil {
		t.Error("the runner was invoked")
	}
}

// A new pairing starts from an empty Navi home, but deletes nothing.
func TestDevNaviSetsTheOldHomeAside(t *testing.T) {
	for name, marker := range map[string]string{"another sandbox": "sb-old\n", "unrecorded": ""} {
		t.Run(name, func(t *testing.T) {
			f := newNaviFixture(t)
			naviHome := filepath.Join(f.home, ".navi")
			putWork(t, naviHome)
			if marker != "" {
				if err := os.WriteFile(filepath.Join(naviHome, ".safepit-sandbox-id"), []byte(marker), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, err := f.run(t, map[string]string{"SAFEPIT_SANDBOX_ID": "sb-new", "NAVI_PAIR_CODE": "CODE"}, "start")
			if err != nil {
				t.Fatalf("start: %v: %s", err, out)
			}
			for _, gone := range []string{"config.json", "worktrees"} {
				if _, err := os.Stat(filepath.Join(naviHome, gone)); err == nil {
					t.Errorf("%s is still in the Navi home", gone)
				}
			}
			old, _ := filepath.Glob(naviHome + ".old-*")
			if len(old) != 1 || !strings.Contains(out, old[0]) {
				t.Fatalf("set aside: %v; said: %s", old, out)
			}
			if st, err := os.Stat(old[0]); err != nil || st.Mode().Perm() != 0o700 {
				t.Errorf("%v, %v; want mode 0700", st, err)
			}
			if got := f.read(t, filepath.Join(old[0], "worktrees/a/main.go")); got != "not pushed" {
				t.Errorf("work: %q", got)
			}
		})
	}
}

func TestDevNaviRestartsAnUpdatedRunner(t *testing.T) {
	f := newNaviFixture(t)
	if out, err := f.run(t, map[string]string{"SAFEPIT_SANDBOX_ID": "sb-up", "NAVI_PAIR_CODE": "CODE"}, "start"); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	calls := filepath.Join(f.state, "calls")
	f.waitRead(t, calls, "pair\nrunner\n")
	// As the runner's update does: a new file moved over the old one.
	bin := filepath.Join(f.bin, "navi-runner")
	if err := os.WriteFile(bin+".new", []byte(f.read(t, bin)), 0o755); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(bin+".new", later, later); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(bin+".new", bin); err != nil {
		t.Fatal(err)
	}
	f.waitRead(t, calls, "pair\nrunner\nusr2\nrunner\n")
	if out, err := f.run(t, nil, "status"); err != nil {
		t.Fatalf("status: %v: %s", err, out)
	}
}

// A stop and a start don't do from a turn of the runner: the stop ends the turn,
// and with it the shell that would start it again.
func TestDevNaviRestart(t *testing.T) {
	f := newNaviFixture(t)
	if out, err := f.run(t, nil, "restart"); err == nil || !strings.Contains(out, "dev-navi start") {
		t.Fatalf("restart of a stopped runner: %v: %s", err, out)
	}
	env := map[string]string{"SAFEPIT_SANDBOX_ID": "sb-one", "NAVI_PAIR_CODE": "code"}
	if out, err := f.run(t, env, "start"); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	calls := filepath.Join(f.state, "calls")
	f.waitRead(t, calls, "pair\nrunner\n")
	f.waitRead(t, filepath.Join(f.state, "runner.navi-home"), filepath.Join(f.home, ".navi")+"\n")
	pidfile := filepath.Join(f.home, ".navi", "supervisor.pid")
	supervisor := f.read(t, pidfile)
	if out, err := f.run(t, nil, "restart"); err != nil {
		t.Fatalf("restart: %v: %s", err, out)
	}
	f.waitRead(t, calls, "pair\nrunner\nrunner\n")
	if got := f.read(t, pidfile); got != supervisor { // it keeps the sandbox awake
		t.Errorf("supervisor %q, want still %q", got, supervisor)
	}
}

// Navi's browser is a Chrome with a window. Without a screen for it the runner
// refuses to start it.
func TestDevNaviKeepsAScreenForTheRunner(t *testing.T) {
	f := newNaviFixture(t)
	stub := `#!/bin/sh
echo "$*" >> "$FAKE_STATE/screens"
echo "$$" > "$FAKE_STATE/screen.pid"
trap 'exit 0' TERM
while true; do sleep 0.1; done
`
	if err := os.WriteFile(filepath.Join(f.bin, "Xvfb"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := f.run(t, map[string]string{"SAFEPIT_SANDBOX_ID": "sb-x", "NAVI_PAIR_CODE": "CODE"}, "start"); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	f.waitRead(t, filepath.Join(f.state, "runner.display"), ":1\n")
	const args = ":1 -screen 0 1440x900x24 -nolisten tcp -noreset\n"
	screens := filepath.Join(f.state, "screens")
	f.waitRead(t, screens, args)

	// One that dies comes back: the runner keeps the DISPLAY it started with.
	pidfile := filepath.Join(f.state, "screen.pid")
	if out, err := exec.Command("kill", strings.TrimSpace(f.read(t, pidfile))).CombinedOutput(); err != nil {
		t.Fatalf("kill the screen: %v: %s", err, out)
	}
	f.waitRead(t, screens, args+args)

	pid := strings.TrimSpace(f.read(t, pidfile))
	if out, err := f.run(t, nil, "stop"); err != nil {
		t.Fatalf("stop: %v: %s", err, out)
	}
	if exec.Command("kill", "-0", pid).Run() == nil {
		t.Error("the screen is still up after stop")
	}

	// Also the screen of a supervisor that had no time to stop it.
	if out, err := f.run(t, map[string]string{"SAFEPIT_SANDBOX_ID": "sb-x"}, "start"); err != nil {
		t.Fatalf("start again: %v: %s", err, out)
	}
	f.waitRead(t, screens, args+args+args)
	supervisor := strings.TrimSpace(f.read(t, filepath.Join(f.home, ".navi", "supervisor.pid")))
	runner := strings.TrimSpace(f.read(t, filepath.Join(f.home, ".navi", "runner.pid")))
	if out, err := exec.Command("kill", "-KILL", supervisor, runner).CombinedOutput(); err != nil {
		t.Fatalf("kill the supervisor: %v: %s", err, out)
	}
	if out, err := f.run(t, nil, "stop"); err != nil {
		t.Fatalf("stop: %v: %s", err, out)
	}
	time.Sleep(1500 * time.Millisecond) // one that is kept up comes back after 1 s
	pid = strings.TrimSpace(f.read(t, pidfile))
	if exec.Command("kill", "-0", pid).Run() == nil {
		t.Error("the screen of a killed supervisor is still up after stop")
		_ = exec.Command("kill", "-KILL", pid).Run()
	}
}

func TestDevNaviLeavesAnotherDisplayAlone(t *testing.T) {
	f := newNaviFixture(t)
	if err := os.WriteFile(filepath.Join(f.bin, "Xvfb"), []byte("#!/bin/sh\necho up >> \"$FAKE_STATE/screens\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"SAFEPIT_SANDBOX_ID": "sb-y", "NAVI_PAIR_CODE": "CODE", "DISPLAY": ":7"}
	if out, err := f.run(t, env, "start"); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	f.waitRead(t, filepath.Join(f.state, "runner.display"), ":7\n")
	if _, err := os.Stat(filepath.Join(f.state, "screens")); err == nil {
		t.Error("a screen was started beside the one given")
	}
}

// The runner's log is cut while the runner writes to it, also after an update,
// when the runner may take long to restart.
func TestDevNaviCutsTheLogOfTheRunner(t *testing.T) {
	f := newNaviFixture(t)
	if out, err := f.run(t, map[string]string{"SAFEPIT_SANDBOX_ID": "sb-log", "NAVI_PAIR_CODE": "CODE"}, "start"); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	naviHome := filepath.Join(f.home, ".navi")
	log, before := filepath.Join(naviHome, "runner.log"), filepath.Join(naviHome, "runner.log.1")
	f.waitRead(t, filepath.Join(f.state, "calls"), "pair\nrunner\n")
	for _, last := range []string{"first", "second"} {
		w, err := os.OpenFile(log, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		// Only the last, short write takes it over the limit: a cut in the middle of
		// a long one would lose its rest.
		const line = "a line of the runner\n"
		for _, text := range []string{strings.Repeat(line, 8<<20/len(line)), line + last + "\n"} {
			if _, err := w.WriteString(text); err != nil {
				t.Fatal(err)
			}
		}
		f.waitEmpty(t, log)
		if got := f.read(t, before); !strings.HasSuffix(got, "\n"+last+"\n") || len(got) > 10<<20 {
			t.Fatalf("runner.log.1 has %d bytes and does not end with %q", len(got), last)
		}
		// The same open file goes on, from the start of the emptied log.
		if _, err := w.WriteString("after " + last + "\n"); err != nil {
			t.Fatal(err)
		}
		if got := f.read(t, log); got != "after "+last+"\n" {
			t.Fatalf("log after the cut: %q", got)
		}
		if out, err := f.run(t, nil, "logs", "2"); err != nil || out != last+"\nafter "+last+"\n" {
			t.Fatalf("logs 2: %v: %q", err, out)
		}
		if out, err := f.run(t, nil, "logs", "1"); err != nil || out != "after "+last+"\n" {
			t.Fatalf("logs 1: %v: %q", err, out)
		}
	}
}

// A runner that was told of its update still runs its turns, and still logs.
func TestDevNaviCutsTheLogAfterAnUpdate(t *testing.T) {
	f := newNaviFixture(t)
	bin := filepath.Join(f.bin, "navi-runner")
	busy := strings.Replace(f.read(t, bin), `>> "$state/calls"; exit 0' USR2`, `>> "$state/calls"' USR2`, 1)
	if busy == f.read(t, bin) {
		t.Fatal("the stub changed")
	}
	if err := os.WriteFile(bin, []byte(busy), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := f.run(t, map[string]string{"SAFEPIT_SANDBOX_ID": "sb-log", "NAVI_PAIR_CODE": "CODE"}, "start"); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	calls := filepath.Join(f.state, "calls")
	f.waitRead(t, calls, "pair\nrunner\n")
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(bin, later, later); err != nil {
		t.Fatal(err)
	}
	f.waitRead(t, calls, "pair\nrunner\nusr2\n")
	log := filepath.Join(f.home, ".navi", "runner.log")
	if err := os.WriteFile(log, make([]byte, 9<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	f.waitEmpty(t, log)
	if got := f.read(t, calls); got != "pair\nrunner\nusr2\n" {
		t.Fatalf("calls %q: the runner is told of an update once", got)
	}
}

// What was cut from the log is a log too: it is no pairing, and stays.
func TestDevNaviKeepsTheCutLogWithTheLog(t *testing.T) {
	f := newNaviFixture(t)
	naviHome := filepath.Join(f.home, ".navi")
	if err := os.MkdirAll(naviHome, 0o700); err != nil {
		t.Fatal(err)
	}
	before := filepath.Join(naviHome, "runner.log.1")
	if err := os.WriteFile(before, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := f.run(t, map[string]string{"SAFEPIT_SANDBOX_ID": "sb-log"}, "start"); err != nil {
		t.Fatalf("start without a code: %v: %s", err, out)
	}
	if out, err := f.run(t, map[string]string{"SAFEPIT_SANDBOX_ID": "sb-log", "NAVI_PAIR_CODE": "CODE"}, "start"); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	if got := f.read(t, before); got != "before\n" {
		t.Errorf("runner.log.1: %q", got)
	}
	if old, _ := filepath.Glob(naviHome + ".old-*"); len(old) != 0 {
		t.Errorf("set aside: %v", old)
	}
}

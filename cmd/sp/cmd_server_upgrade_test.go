package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/handover"
	sprelease "github.com/Danutu89/safepit/internal/release"
)

// --- a fake host ---------------------------------------------------------------

// fakeUnit is a systemd unit and the process it runs.
type fakeUnit struct {
	active    bool
	program   string // what the main process runs, by its real path
	canReload bool
	link      bool // the running process answers sp server status
	sandboxes int
	enabled   bool
	url       string // of its gateway on this machine, as sp server status says
}

type fakeHost struct {
	mu      sync.Mutex
	t       *testing.T
	root    string
	dataDir string // as the env file names it, under root
	units   map[string]*fakeUnit
	calls   []string
	// handover, if set, fails the handover with it.
	handover error
	failsAt  string // only for this unit
	// handed is the content of next-version during the handover.
	handed string
	flags  string // its other lines
	// lose is how many sandboxes clients deleted during the handover.
	lose    int
	ended   map[string]string // by themselves, since the handover
	proofs  int
	ready   map[string]bool // gateway instances whose /readyz is 200; nil: all
	healthz string          // a version /healthz says, instead of the program's
	// What the running process reports it can't hand over, and how many old
	// processes still drain.
	blockers []blocker
	old      int
	idle     bool   // clients only keep idle connections to the old ones
	restart  string // why it can only be restarted
	asked    []endpoint
}

func (h *fakeHost) log(format string, a ...any) {
	h.calls = append(h.calls, fmt.Sprintf(format, a...))
}

func (h *fakeHost) unit(name string) *fakeUnit {
	u := h.units[name]
	if u == nil {
		u = &fakeUnit{}
		h.units[name] = u
	}
	return u
}

func (h *fakeHost) versionOf(program string) string {
	v, err := versionOf(context.Background(), program)
	if err != nil {
		return ""
	}
	return v
}

func (h *fakeHost) installed() string {
	p, err := filepath.EvalSymlinks(filepath.Join(h.root, "usr/local/bin/sp"))
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *fakeHost) Status(_ context.Context, unit, dataDir string) (*serverStatus, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	u := h.unit(unit)
	if !u.active || !u.link {
		return nil, errNoLink
	}
	if dataDir != h.dataDir {
		h.t.Errorf("status of %s in %s, want %s", unit, dataDir, h.dataDir)
	}
	st := &serverStatus{Version: h.versionOf(u.program), PID: 42,
		Sandboxes: map[string]int{"running": u.sandboxes}, Blockers: h.blockers, Restart: h.restart, URL: u.url}
	if h.handed != "" {
		st.Ended = h.ended
	}
	open := map[string]int{"exec": 1}
	if h.idle {
		open = nil
	}
	for i := range h.old {
		st.Old = append(st.Old, oldProcess{Version: "0.0.9", PID: 10 + i, Until: "02:02", Open: open})
	}
	return st, nil
}

func (h *fakeHost) Handover(_ context.Context, unit string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.log("reload %s", unit)
	b, err := os.ReadFile(filepath.Join(h.dataDir, "next-version"))
	if err != nil {
		h.t.Errorf("no next-version during the handover: %v", err)
	}
	if st, err := os.Stat(filepath.Join(h.dataDir, "next-version")); err == nil && st.Mode().Perm() != 0o600 {
		h.t.Errorf("mode of next-version: %v", st.Mode())
	}
	h.handed, h.flags, _ = strings.Cut(strings.TrimSpace(string(b)), "\n")
	if h.handover != nil && (h.failsAt == "" || h.failsAt == unit) {
		return h.handover
	}
	u := h.unit(unit)
	u.program = h.handed
	u.sandboxes -= h.lose
	return nil
}

func (h *fakeHost) Restart(_ context.Context, unit string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.log("restart %s", unit)
	u := h.unit(unit)
	u.program, u.active = h.installed(), true
	return nil
}

func (h *fakeHost) Active(_ context.Context, unit string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.unit(unit).active
}

func (h *fakeHost) Instances(context.Context) (n []int, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, u := range h.units {
		var i int
		if _, err := fmt.Sscanf(name, "safepit-gateway@%d.service", &i); err == nil && u.active {
			n = append(n, i)
		}
	}
	slices.Sort(n)
	return n, nil
}

func (h *fakeHost) CanReload(_ context.Context, unit string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.unit(unit).canReload
}

func (h *fakeHost) Start(_ context.Context, unit string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.log("start %s", unit)
	u := h.unit(unit)
	u.program, u.active, u.canReload, u.link = h.installed(), true, true, true
	return nil
}

func (h *fakeHost) Stop(_ context.Context, unit string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.log("stop %s", unit)
	h.unit(unit).active = false
	return nil
}

func (h *fakeHost) Enable(_ context.Context, unit string, on bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.log("enable %s %v", unit, on)
	h.unit(unit).enabled = on
	return nil
}

func (h *fakeHost) DaemonReload(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.log("daemon-reload")
	return nil
}

func (h *fakeHost) Program(_ context.Context, unit string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	u := h.unit(unit)
	if !u.active {
		return "", errors.New("not running")
	}
	return u.program, nil
}

func (h *fakeHost) Get(_ context.Context, at endpoint, path string) (int, []byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked = append(h.asked, at)
	if path == "/readyz" {
		for name, u := range h.units {
			if strings.HasPrefix(name, "safepit-gateway@") && u.active && h.ready != nil && !h.ready[name] {
				return http.StatusServiceUnavailable, nil, nil
			}
		}
		return http.StatusOK, nil, nil
	}
	v := h.healthz
	for _, u := range h.units {
		if u.active && v == "" {
			v = h.versionOf(u.program)
		}
	}
	return http.StatusOK, []byte(`{"status":"ok","version":"` + v + `"}`), nil
}

func (h *fakeHost) Proof(_ context.Context, at endpoint, key string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked = append(h.asked, at)
	if key != "sp_proof_key" {
		h.t.Errorf("proof with key %q", key)
	}
	h.proofs++
	return nil
}

// --- the machine ------------------------------------------------------------

var serverAsset = "safepit-linux-" + goruntime.GOARCH

// fakeServerSP is an sp of version v for the server: it answers version, release
// pins (when pins is not empty) and migrate. migrate --check exits with the
// number in the file migrate-check beside it, if there is one.
func fakeServerSP(v, pins string) string {
	s := "#!/bin/sh\ndir=$(dirname \"$0\")\n[ \"$1\" != migrate ] || echo \"$* url=${SAFEPIT_DATABASE_URL:-}\" >> \"$SAFEPIT_TEST_MIGRATE.log\"\ncase \"$1 ${2:-}\" in\n" +
		"  'version ') echo safepit " + v + " ;;\n" +
		"  'release handover') [ ! -f \"$SAFEPIT_TEST_MIGRATE.old\" ] || exit 2; echo " + fmt.Sprint(handover.Protocol) + " ;;\n" +
		"  'migrate --check') [ ! -f \"$SAFEPIT_TEST_MIGRATE\" ] || exit \"$(cat \"$SAFEPIT_TEST_MIGRATE\")\" ;;\n" +
		"  'migrate '*) ;;\n" +
		"  'template pull') echo \"$*\" >> \"$SAFEPIT_TEST_MIGRATE.templates\" ;;\n"
	if pins != "" {
		s += "  'release pins') cat <<'EOF'\n" + pins + "\nEOF\n ;;\n"
	}
	return s + "  *) echo \"sp: unknown command $1\" >&2; exit 2 ;;\nesac\n"
}

type serverWorld struct {
	t      *testing.T
	root   string
	host   *fakeHost
	data   string // the data directory, under root
	unit   string
	pins   string
	keys   []ed25519.PublicKey
	inUse  []string
	answer bool // what the operator answers on a terminal; no terminal if false
	free   int64
}

const serverUnitText = "[Service]\nExecStart=/usr/local/bin/sp server\n"

// newServerWorld is a machine with sp v installed as a regular file in
// /usr/local/bin, as install.sh puts it, and its unit running.
func newServerWorld(t *testing.T, v string) *serverWorld {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &serverWorld{t: t, root: root, unit: "safepit-server.service", free: 10 << 30}
	w.data = filepath.Join(root, "var/lib/safepit")
	w.write("etc/safepit/server.env", "SAFEPIT_DATA_DIR=/var/lib/safepit\nSAFEPIT_LISTEN=127.0.0.1:8080\nSAFEPIT_PUBLIC_URL=http://localhost:8080\nSAFEPIT_RUNTIME=gvisor\n", 0o600)
	w.write("etc/safepit/api-key", "sp_proof_key\n", 0o600)
	w.write("etc/systemd/system/safepit-server.service", serverUnitText, 0o644)
	w.write("usr/local/bin/sp", fakeServerSP(v, ""), 0o755)
	os.MkdirAll(w.data, 0o700)
	t.Setenv("SAFEPIT_TEST_MIGRATE", filepath.Join(root, "migrate-check"))
	t.Setenv("SAFEPIT_API_KEY", "")
	t.Setenv("SAFEPIT_DATABASE_URL", "")
	t.Setenv("SAFEPIT_DOWNLOAD_URL", "")
	w.host = &fakeHost{t: t, root: root, dataDir: w.data, units: map[string]*fakeUnit{
		w.unit: {active: true, program: filepath.Join(root, "usr/local/bin/sp"), canReload: true, link: true, sandboxes: 3},
	}}
	replace(t, &version, v)
	return w
}

func (w *serverWorld) write(name, content string, mode os.FileMode) string {
	w.t.Helper()
	p := filepath.Join(w.root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		w.t.Fatal(err)
	}
	return p
}

// release writes a release directory of version v and returns its path.
func (w *serverWorld) release(v string, change ...func(fakeRelease)) string {
	w.t.Helper()
	dir := filepath.Join(w.root, "releases", v)
	rel := fakeRelease{serverAsset: fakeServerSP(v, w.pins), "safepit-server.service": serverUnitText + "ExecReload=/usr/local/bin/sp server handover\n"}
	rel["SHA256SUMS"] = sumsOf(rel)
	for _, c := range change {
		c(rel)
	}
	os.RemoveAll(dir)
	os.MkdirAll(dir, 0o755)
	for name, body := range rel {
		os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755)
	}
	return dir
}

func (w *serverWorld) upgrader(args ...string) (*serverUpgrade, error) {
	w.t.Helper()
	u, err := parseServerUpgrade(args)
	if err != nil {
		return nil, err
	}
	u.host = w.host
	u.root = w.root
	u.isRoot = func() bool { return true }
	u.free = func(string) (int64, error) { return w.free, nil }
	u.programs = func() []string { return w.inUse }
	u.machine = "x86_64"
	u.keys = func() []ed25519.PublicKey { return w.keys }
	u.poll = 0
	u.wait = 200 * time.Millisecond
	if w.answer {
		u.ask = func(string) bool { return true }
	}
	return u, nil
}

func (w *serverWorld) run(args ...string) (code int, out string, err error) {
	w.t.Helper()
	u, err := w.upgrader(args...)
	if err != nil {
		return 1, "", err
	}
	stdout, stderr, err := runCLI(w.t, "", func() error {
		code, err = u.run(context.Background())
		return err
	})
	if err != nil && code == 0 {
		code = 1
	}
	return code, stdout + stderr, err
}

func (w *serverWorld) lib(p ...string) string {
	return filepath.Join(append([]string{w.root, "usr/local/lib/safepit"}, p...)...)
}

// has checks that /usr/local/bin/sp is version v, by a link into its directory.
func (w *serverWorld) has(v string) {
	w.t.Helper()
	bin := filepath.Join(w.root, "usr/local/bin/sp")
	target, err := os.Readlink(bin)
	if err != nil || target != w.lib("versions", v, "sp") {
		w.t.Errorf("%s links to %q, %v; want %s", bin, target, err, w.lib("versions", v, "sp"))
	}
	if got := w.host.versionOf(bin); got != v {
		w.t.Errorf("installed: %q, want %s", got, v)
	}
}

func (w *serverWorld) running() string {
	return w.host.versionOf(w.host.units[w.unit].program)
}

func wantCode(t *testing.T, code, want int, out string, err error) {
	t.Helper()
	if code != want {
		t.Errorf("exit code %d, want %d; error %v; output:\n%s", code, want, err, out)
	}
}

// --- the tests ------------------------------------------------------------------

func TestServerUpgradeHandover(t *testing.T) {
	w := newServerWorld(t, "0.1.0")
	rel := w.release("0.2.0")
	os.WriteFile(filepath.Join(w.root, "migrate-check"), []byte("0"), 0o644)
	code, out, err := w.run("--from", rel)
	wantCode(t, code, 0, out, err)
	w.has("0.2.0")
	if w.running() != "0.2.0" {
		t.Errorf("running %s", w.running())
	}
	// The new binary was named in next-version, not yet in the path.
	if w.host.handed != w.lib("versions", "0.2.0", "sp") {
		t.Errorf("handed over to %q", w.host.handed)
	}
	if _, err := os.Stat(filepath.Join(w.data, "next-version")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("next-version is left: %v", err)
	}
	// The binary before is kept, with its version.
	if v := w.host.versionOf(w.lib("versions", "0.1.0", "sp")); v != "0.1.0" {
		t.Errorf("the version before: %q", v)
	}
	if b, _ := os.ReadFile(w.lib("previous")); strings.TrimSpace(string(b)) != "0.1.0" {
		t.Errorf("previous: %q", b)
	}
	// The unit with ExecReload is installed after the handover.
	if b, _ := os.ReadFile(filepath.Join(w.root, "etc/systemd/system/safepit-server.service")); !strings.Contains(string(b), "ExecReload=") {
		t.Errorf("unit: %q", b)
	}
	if !slices.Equal(w.host.calls, []string{"reload safepit-server.service", "daemon-reload"}) {
		t.Errorf("calls: %v", w.host.calls)
	}
	if w.host.proofs != 1 {
		t.Errorf("%d proofs", w.host.proofs)
	}
	for _, s := range []string{"handed over", "0.1.0 -> 0.2.0", "3 sandboxes", noReleaseKey} {
		if !strings.Contains(out, s) {
			t.Errorf("output has no %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "sp_proof_key") {
		t.Error("the API key was printed")
	}

	// Again: nothing to do.
	w.host.calls = nil
	code, out, err = w.run("--from", rel)
	wantCode(t, code, 0, out, err)
	if !strings.Contains(out, "already") || len(w.host.calls) != 0 {
		t.Errorf("a second run: %v\n%s", w.host.calls, out)
	}

	// And back, the same way.
	version = "0.2.0"
	code, out, err = w.run("--to-previous")
	wantCode(t, code, 0, out, err)
	w.has("0.1.0")
	if w.running() != "0.1.0" {
		t.Errorf("running %s after --to-previous", w.running())
	}
	// With the unit that it had: it may not know what is in the newer one.
	if b, _ := os.ReadFile(filepath.Join(w.root, "etc/systemd/system/safepit-server.service")); string(b) != serverUnitText {
		t.Errorf("the unit after --to-previous: %q", b)
	}
	if b, _ := os.ReadFile(w.lib("previous")); strings.TrimSpace(string(b)) != "0.2.0" {
		t.Errorf("previous: %q", b)
	}
}

func TestServerUpgradeHandoverFails(t *testing.T) {
	w := newServerWorld(t, "0.1.0")
	w.host.handover = errors.New("the new process did not adopt sb1")
	code, out, err := w.run("--from", w.release("0.2.0"))
	wantCode(t, code, upgradeHandoverFailed, out, err)
	wantErr(t, err, "did not adopt sb1")
	wantErr(t, err, "the old process serves")
	if b, _ := os.ReadFile(filepath.Join(w.root, "usr/local/bin/sp")); string(b) != fakeServerSP("0.1.0", "") {
		t.Errorf("/usr/local/bin/sp changed: %q", b)
	}
	if _, err := os.Stat(filepath.Join(w.data, "next-version")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("next-version is left: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(w.root, "etc/systemd/system/safepit-server.service")); string(b) != serverUnitText {
		t.Errorf("the unit changed: %q", b)
	}
	if w.running() != "0.1.0" {
		t.Errorf("running %s", w.running())
	}
}

func TestServerUpgradeRestartWhenThereIsNoLink(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(u *fakeUnit)
	}{
		{"no ExecReload", func(u *fakeUnit) { u.canReload = false }},
		{"an old process", func(u *fakeUnit) { u.link = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newServerWorld(t, "0.1.0")
			tc.set(w.host.units[w.unit])
			rel := w.release("0.2.0")
			code, out, err := w.run("--from", rel)
			wantCode(t, code, 1, out, err)
			wantErr(t, err, "--yes")
			if !strings.Contains(out, "gVisor") || !strings.Contains(out, "end") {
				t.Errorf("it does not say what ends:\n%s", out)
			}
			if len(w.host.calls) != 0 || w.running() != "0.1.0" {
				t.Errorf("without --yes: %v", w.host.calls)
			}
			code, out, err = w.run("--from", rel, "--yes")
			wantCode(t, code, 0, out, err)
			w.has("0.2.0")
			if !slices.Contains(w.host.calls, "restart safepit-server.service") || slices.Contains(w.host.calls, "reload safepit-server.service") {
				t.Errorf("calls: %v", w.host.calls)
			}
			if w.running() != "0.2.0" {
				t.Errorf("running %s", w.running())
			}
		})
	}
	// On a terminal it asks.
	w := newServerWorld(t, "0.1.0")
	w.host.units[w.unit].canReload = false
	w.answer = true
	code, out, err := w.run("--from", w.release("0.2.0"))
	wantCode(t, code, 0, out, err)
	w.has("0.2.0")
}

func TestServerUpgradeProofFails(t *testing.T) {
	for _, tc := range []struct {
		name, err string
		set       func(w *serverWorld)
	}{
		{"a sandbox ended", "sb1 (its VM exited)", func(w *serverWorld) { w.host.ended = map[string]string{"sb1": "its VM exited"} }},
		{"another version answers", "/healthz says 0.1.0", func(w *serverWorld) { w.host.healthz = "0.1.0" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newServerWorld(t, "0.1.0")
			tc.set(w)
			code, out, err := w.run("--from", w.release("0.2.0"))
			wantCode(t, code, upgradeProofFailed, out, err)
			wantErr(t, err, tc.err)
			wantErr(t, err, "sp server upgrade --to-previous")
			// Nothing goes back by itself.
			w.has("0.2.0")
		})
	}
}

func TestServerUpgradeRefuses(t *testing.T) {
	k := releaseKey(t)
	otherSeed, _, _ := sprelease.GenerateKey(nil)
	other, _ := sprelease.ParsePrivateKey(otherSeed)
	for _, tc := range []struct {
		name, err string
		from      string // version of the release
		args      []string
		set       func(w *serverWorld)
		change    func(fakeRelease)
	}{
		{name: "not root", err: "as root", from: "0.2.0", set: func(w *serverWorld) {}},
		{name: "skips a minor version", err: "skip", from: "0.3.0"},
		{name: "goes back two", err: "skip", from: "0.1.0", set: func(w *serverWorld) {
			w.write("usr/local/bin/sp", fakeServerSP("0.3.0", ""), 0o755)
			version = "0.3.0"
		}},
		{name: "a broken file", err: "checksum mismatch", from: "0.2.0", change: func(r fakeRelease) { r[serverAsset] += "#" }},
		{name: "signed by another key", err: "not one of a release key", from: "0.2.0", change: func(r fakeRelease) {
			r[sprelease.SigFile] = string(sprelease.Sign(other, []byte(r["SHA256SUMS"])))
		}},
		{name: "no room", err: "free", from: "0.2.0", set: func(w *serverWorld) { w.free = 1 << 20 }},
		{name: "a sandbox that can't be handed over", err: "sb9: no jailer", from: "0.2.0", set: func(w *serverWorld) {
			w.host.blockers = []blocker{{Sandbox: "sb9", Reason: "no jailer"}}
		}},
		{name: "two old processes drain", err: "two old processes", from: "0.2.0", set: func(w *serverWorld) {
			w.host.old = 2
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newServerWorld(t, "0.1.0")
			w.keys = releaseKeys()
			if tc.set != nil {
				tc.set(w)
			}
			changes := []func(fakeRelease){func(r fakeRelease) {
				r[sprelease.SigFile] = string(sprelease.Sign(k, []byte(r["SHA256SUMS"])))
			}}
			if tc.change != nil {
				changes = append(changes, tc.change)
			}
			rel := w.release(tc.from, changes...)
			u, err := w.upgrader("--from", rel)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "not root" {
				u.isRoot = func() bool { return false }
			}
			var code int
			_, _, err = runCLI(t, "", func() error {
				code, err = u.run(context.Background())
				return err
			})
			wantErr(t, err, tc.err)
			if code == 0 {
				t.Error("exit code 0")
			}
			if len(w.host.calls) != 0 {
				t.Errorf("calls: %v", w.host.calls)
			}
			if _, err := os.Lstat(w.lib("versions", tc.from)); err == nil {
				t.Errorf("version %s was kept", tc.from)
			}
			if st, err := os.Lstat(filepath.Join(w.root, "usr/local/bin/sp")); err != nil || !st.Mode().IsRegular() {
				t.Errorf("/usr/local/bin/sp changed: %v, %v", st.Mode(), err)
			}
		})
	}
}

func TestServerUpgradeCheck(t *testing.T) {
	w := newServerWorld(t, "0.1.0")
	code, out, err := w.run("--check", "--from", w.release("0.2.0"))
	wantCode(t, code, 0, out, err)
	for _, s := range []string{"0.2.0", "hand over", "3 sandboxes"} {
		if !strings.Contains(out, s) {
			t.Errorf("--check does not say %q:\n%s", s, out)
		}
	}
	if len(w.host.calls) != 0 || w.running() != "0.1.0" {
		t.Errorf("--check changed something: %v", w.host.calls)
	}
	if _, err := os.Stat(w.lib("versions", "0.2.0")); err == nil {
		t.Error("--check kept the download")
	}
}

func TestServerUpgradeGoesOnAfterAnInterruption(t *testing.T) {
	w := newServerWorld(t, "0.1.0")
	rel := w.release("0.2.0")
	// What a run killed during the download left, and a stale next-version.
	os.MkdirAll(w.lib("versions", ".0.2.0.partial-1"), 0o755)
	os.WriteFile(filepath.Join(w.data, "next-version"), []byte("/somewhere/sp\n"), 0o600)
	code, out, err := w.run("--from", rel)
	wantCode(t, code, 0, out, err)
	w.has("0.2.0")
	if _, err := os.Stat(w.lib("versions", ".0.2.0.partial-1")); err == nil {
		t.Error("the partial download is left")
	}
	if !strings.Contains(out, "next-version") {
		t.Errorf("the stale next-version is not named:\n%s", out)
	}

	// Killed after the handover, before the binary was installed: the next run
	// finishes without handing over again.
	version = "0.2.0"
	w.pins = ""
	rel3 := w.release("0.3.0")
	u, _ := w.upgrader("--from", rel3)
	u.afterHandover = func() { panic("killed") }
	func() {
		defer func() { recover() }()
		runCLI(t, "", func() error { _, err := u.run(context.Background()); return err })
	}()
	if w.running() != "0.3.0" {
		t.Fatalf("running %s", w.running())
	}
	w.has("0.2.0")
	w.host.calls = nil
	code, out, err = w.run("--from", rel3)
	wantCode(t, code, 0, out, err)
	w.has("0.3.0")
	if slices.Contains(w.host.calls, "reload safepit-server.service") {
		t.Errorf("handed over again: %v", w.host.calls)
	}
	if b, _ := os.ReadFile(w.lib("previous")); strings.TrimSpace(string(b)) != "0.2.0" {
		t.Errorf("previous: %q", b)
	}
}

func TestServerUpgradeKeepsThreeVersions(t *testing.T) {
	w := newServerWorld(t, "0.1.0")
	for i, v := range []string{"0.2.0", "0.3.0", "0.4.0", "0.5.0"} {
		if i == 3 {
			// A process still runs 0.2.0: it stays.
			w.inUse = []string{w.lib("versions", "0.2.0", "sp")}
		}
		code, out, err := w.run("--from", w.release(v))
		wantCode(t, code, 0, out, err)
		version = v
	}
	entries, _ := os.ReadDir(w.lib("versions"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"0.2.0", "0.3.0", "0.4.0", "0.5.0"}; !slices.Equal(names, want) {
		t.Errorf("kept %v, want %v", names, want)
	}
}

func TestServerUpgradeMigrations(t *testing.T) {
	w := newServerWorld(t, "0.1.0")
	w.write("var/lib/safepit/safepit.db", "", 0o600)
	os.WriteFile(filepath.Join(w.root, "migrate-check"), []byte("3"), 0o644)
	var backedUp string
	u, _ := w.upgrader("--from", w.release("0.2.0"))
	u.backup = func(_ context.Context, db, to string) error {
		backedUp = db + " -> " + to
		return os.WriteFile(to, []byte("copy"), 0o600)
	}
	var code int
	stdout, stderr, err := runCLI(t, "", func() (err error) { code, err = u.run(context.Background()); return err })
	wantCode(t, code, 0, stdout+stderr, err)
	if !strings.HasPrefix(backedUp, filepath.Join(w.data, "safepit.db")+" -> "+filepath.Join(w.data, "backups")) {
		t.Errorf("backup: %q", backedUp)
	}
	if !strings.Contains(stdout+stderr, "backed up") {
		t.Errorf("output:\n%s%s", stdout, stderr)
	}

	// Postgres: the operator confirms there is a backup, and the new sp migrates.
	w = newServerWorld(t, "0.1.0")
	const dsn = "postgres://u:hush@db/safepit"
	w.write("etc/safepit/server.env", "SAFEPIT_DATA_DIR=/var/lib/safepit\nSAFEPIT_STORE=postgres\nSAFEPIT_DATABASE_URL="+dsn+"\n", 0o600)
	os.WriteFile(filepath.Join(w.root, "migrate-check"), []byte("3"), 0o644)
	rel := w.release("0.2.0")
	code, out, err := w.run("--from", rel)
	wantCode(t, code, 1, out, err)
	wantErr(t, err, "backup")
	code, out, err = w.run("--from", rel, "--yes")
	wantCode(t, code, 0, out, err)
	// Both times it is told which database: without --store it takes SQLite.
	b, _ := os.ReadFile(filepath.Join(w.root, "migrate-check.log"))
	calls := strings.Split(strings.TrimSpace(string(b)), "\n")
	if calls[0] != "migrate --check --store=postgres url="+dsn || calls[len(calls)-1] != "migrate --store=postgres url="+dsn {
		t.Errorf("migrate ran: %q", calls)
	}

	// A DSN in the unit's --store is not repeated in the arguments.
	w = newServerWorld(t, "0.1.0")
	w.write("etc/safepit/server.env", "SAFEPIT_DATA_DIR=/var/lib/safepit\nSAFEPIT_STORE="+dsn+"\n", 0o600)
	code, out, err = w.run("--from", w.release("0.2.0"))
	wantCode(t, code, 0, out, err)
	if b, _ := os.ReadFile(filepath.Join(w.root, "migrate-check.log")); string(b) != "migrate --check --store=postgres url="+dsn+"\n" {
		t.Errorf("migrate ran: %q", b)
	}

	// SQLite somewhere else.
	w = newServerWorld(t, "0.1.0")
	w.write("etc/safepit/server.env", "SAFEPIT_DATA_DIR=/var/lib/safepit\nSAFEPIT_STORE=sqlite:/srv/sp.db\n", 0o600)
	code, out, err = w.run("--from", w.release("0.2.0"))
	wantCode(t, code, 0, out, err)
	if b, _ := os.ReadFile(filepath.Join(w.root, "migrate-check.log")); string(b) != "migrate --check --store=sqlite:"+w.root+"/srv/sp.db url=\n" {
		t.Errorf("migrate ran: %q", b)
	}

	// Without an answer from Postgres nobody knows, and that is said.
	w = newServerWorld(t, "0.1.0")
	w.write("etc/safepit/server.env", "SAFEPIT_DATA_DIR=/var/lib/safepit\nSAFEPIT_STORE=postgres\nSAFEPIT_DATABASE_URL="+dsn+"\n", 0o600)
	os.WriteFile(filepath.Join(w.root, "migrate-check"), []byte("1"), 0o644)
	code, out, err = w.run("--from", w.release("0.2.0"))
	wantCode(t, code, 1, out, err)
	wantErr(t, err, "sp migrate --check")
	if strings.Contains(out, "hush") {
		t.Error("the password of the database was printed")
	}
}

// tgz is an archive of Firecracker's release, with firecracker and jailer.
func tgz(t *testing.T, version, machine string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	tw := tar.NewWriter(z)
	dir := "release-" + version + "-" + machine + "/"
	for _, name := range []string{"firecracker", "jailer", "seccompiler-bin"} {
		body := "#!/bin/sh\necho " + name + " " + version + "\n"
		tw.WriteHeader(&tar.Header{Name: dir + name + "-" + version + "-" + machine, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	z.Close()
	return b.Bytes()
}

func TestServerUpgradeRuntime(t *testing.T) {
	archive := tgz(t, "v1.20.0", "x86_64")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(archive) }))
	defer srv.Close()
	pins := func(sum []byte) string {
		b, _ := json.Marshal(sprelease.Pins{Firecracker: sprelease.Runtime{Version: "v1.20.0",
			URL:    map[string]string{"x86_64": srv.URL + "/fc.tgz"},
			Digest: map[string]string{"x86_64": fmt.Sprintf("sha256:%x", sum)}}})
		return string(b)
	}
	setup := func(t *testing.T) *serverWorld {
		w := newServerWorld(t, "0.1.0")
		w.write("etc/safepit/server.env", "SAFEPIT_DATA_DIR=/var/lib/safepit\nSAFEPIT_RUNTIME=firecracker\n", 0o600)
		for _, b := range []string{"firecracker", "jailer"} {
			p := w.write("usr/local/lib/safepit/firecracker-v1.19.0/"+b, "#!/bin/sh\n", 0o755)
			os.Symlink(p, filepath.Join(w.root, "usr/local/bin", b))
		}
		return w
	}
	sum := sha256.Sum256(archive)
	links := func(w *serverWorld, v string) {
		t.Helper()
		for _, b := range []string{"firecracker", "jailer"} {
			if got, _ := os.Readlink(filepath.Join(w.root, "usr/local/bin", b)); got != w.lib("firecracker-"+v, b) {
				t.Errorf("%s links to %s, want version %s", b, got, v)
			}
		}
	}

	w := setup(t)
	w.pins = pins(sum[:])
	code, out, err := w.run("--from", w.release("0.2.0"))
	wantCode(t, code, 0, out, err)
	links(w, "v1.20.0")
	if b, _ := os.ReadFile(w.lib("firecracker-v1.20.0", "jailer")); !strings.Contains(string(b), "jailer v1.20.0") {
		t.Errorf("jailer: %q", b)
	}
	// The version before stays, for the VMs that its VMM runs.
	if _, err := os.Stat(w.lib("firecracker-v1.19.0", "firecracker")); err != nil {
		t.Error(err)
	}

	// A failed handover puts the links back.
	w = setup(t)
	w.pins = pins(sum[:])
	w.host.handover = errors.New("refused")
	code, out, err = w.run("--from", w.release("0.2.0"))
	wantCode(t, code, upgradeHandoverFailed, out, err)
	links(w, "v1.19.0")

	// A broken archive is refused before anything changes.
	w = setup(t)
	w.pins = pins(make([]byte, 32))
	code, out, err = w.run("--from", w.release("0.2.0"))
	wantCode(t, code, 1, out, err)
	wantErr(t, err, "checksum mismatch")
	links(w, "v1.19.0")
	if len(w.host.calls) != 0 {
		t.Errorf("calls: %v", w.host.calls)
	}
}

// The templates that sp template pull put here get those of the new release, also
// when it comes from GitHub, where the new sp finds them by itself.
func TestServerUpgradeTemplates(t *testing.T) {
	const old, now = "0.1.0", "0.2.0"
	file := func(name string) string { return name + "-rootfs-" + goruntime.GOARCH + ".tar.gz" }
	sumOf := func(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }
	for _, tc := range []struct{ name, from string }{{name: "GitHub"}, {name: "--from", from: "dir"}, {name: "SAFEPIT_DOWNLOAD_URL", from: "url"}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newServerWorld(t, old)
			env := filepath.Join(w.root, "etc/safepit/server.env")
			w.write("etc/safepit/server.env", strings.Replace(readFile(t, env), "gvisor", "firecracker", 1), 0o600)
			// base is of the old release, docker has what the new one has, and
			// coding-agent is from selfhost.sh.
			for name, from := range map[string]string{"base": "old base", "docker": "docker", "coding-agent": ""} {
				img := w.write("var/lib/safepit/templates/"+name+"/rootfs.ext4", "image", 0o644)
				st, err := os.Lstat(img)
				if err != nil {
					t.Fatal(err)
				}
				if from == "" {
					w.write("var/lib/safepit/selfhost/template-"+name+"-firecracker", "abc\n", 0o600)
					continue
				}
				w.write("var/lib/safepit/templates/"+name+"/pulled.json", fmt.Sprintf(`{"runtime":"firecracker","sha256":%q,"file":"%d %d %d"}`,
					sumOf(from), st.Sys().(*syscall.Stat_t).Ino, st.Size(), st.ModTime().UnixNano()), 0o644)
			}
			rel := fakeRelease{}
			dir := w.release(now, func(r fakeRelease) {
				for _, name := range []string{"base", "docker", "coding-agent"} {
					r[file(name)] = name
				}
				delete(r, "SHA256SUMS")
				r["SHA256SUMS"] = sumsOf(r)
				maps.Copy(rel, r)
			})
			args, want := []string{"v" + now}, "template pull base --data-dir "+w.data+" --runtime firecracker"
			switch tc.from {
			case "":
				(&fakeGitHub{releases: map[string]fakeRelease{"v" + now: rel}}).serve(t)
			case "dir":
				args = []string{"--from", dir}
				want += " --from " + filepath.Join(dir, file("base")) + " --sha256 " + sumOf("base")
			case "url":
				t.Setenv("SAFEPIT_DOWNLOAD_URL", "file://"+dir)
				want += " --from file://" + dir + "/" + file("base") + " --sha256 " + sumOf("base")
			}
			code, out, err := w.run(args...)
			wantCode(t, code, 0, out, err)
			got, _ := os.ReadFile(filepath.Join(w.root, "migrate-check.templates"))
			if string(got) != want+"\n" {
				t.Errorf("the new sp was asked for %q, want %q\n%s", got, want, out)
			}
			if hint := "sudo sp template pull coding-agent --take-over --data-dir " + w.data; !strings.Contains(out, hint) {
				t.Errorf("no %q in %s", hint, out)
			}
		})
	}
}

func TestServerUpgradeGatewayReplicas(t *testing.T) {
	w := newServerWorld(t, "0.1.0")
	w.unit = "safepit-gateway@1.service"
	w.write("etc/safepit/gateway.env", "SAFEPIT_DATA_DIR=/var/lib/safepit\nSAFEPIT_LISTEN=:8080\n", 0o600)
	w.write("etc/systemd/system/safepit-gateway@.service", serverUnitText, 0o644)
	delete(w.host.units, "safepit-server.service")
	old := filepath.Join(w.root, "usr/local/bin/sp")
	w.host.units = map[string]*fakeUnit{
		"safepit-gateway@1.service": {active: true, program: old, enabled: true},
		"safepit-gateway@2.service": {active: true, program: old, enabled: true},
	}
	rel := w.release("0.2.0", func(r fakeRelease) {
		r["safepit-gateway@.service"] = serverUnitText + "# new\n"
		r["SHA256SUMS"] = sumsOf(map[string]string{serverAsset: r[serverAsset], "safepit-gateway@.service": r["safepit-gateway@.service"]})
	})

	// The first new replica never gets ready: it is stopped, and the old ones serve.
	w.host.ready = map[string]bool{}
	code, out, err := w.run("--from", rel)
	wantCode(t, code, upgradeHandoverFailed, out, err)
	wantErr(t, err, "safepit-gateway@101.service")
	if n, _ := w.host.Instances(context.Background()); !slices.Equal(n, []int{1, 2}) {
		t.Errorf("instances: %v", n)
	}
	if b, _ := os.ReadFile(old); string(b) != fakeServerSP("0.1.0", "") {
		t.Errorf("/usr/local/bin/sp is not the old one again")
	}

	w.host.ready, w.host.calls = nil, nil
	code, out, err = w.run("--from", rel)
	wantCode(t, code, 0, out, err)
	w.has("0.2.0")
	want := []string{
		"daemon-reload",
		"start safepit-gateway@101.service", "enable safepit-gateway@101.service true", "enable safepit-gateway@1.service false", "stop safepit-gateway@1.service",
		"start safepit-gateway@102.service", "enable safepit-gateway@102.service true", "enable safepit-gateway@2.service false", "stop safepit-gateway@2.service",
	}
	if !slices.Equal(w.host.calls, want) {
		t.Errorf("calls:\n%v\nwant\n%v", w.host.calls, want)
	}
	// These can hand over: the next upgrade reloads them, one after the other.
	version = "0.2.0"
	w.host.calls = nil
	rel = w.release("0.3.0")
	w.host.handover, w.host.failsAt = errors.New("no memory"), "safepit-gateway@102.service"
	code, out, err = w.run("--from", rel)
	wantCode(t, code, upgradeHandoverFailed, out, err)
	wantErr(t, err, "1 other replicas run 0.3.0")
	w.has("0.2.0")
	w.host.handover, w.host.failsAt = nil, ""
	code, out, err = w.run("--from", rel)
	wantCode(t, code, 0, out, err)
	w.has("0.3.0")
	if want := []string{"reload safepit-gateway@101.service", "reload safepit-gateway@102.service", "reload safepit-gateway@102.service"}; !slices.Equal(w.host.calls, want) {
		t.Errorf("calls: %v, want %v", w.host.calls, want)
	}
	if n, _ := w.host.Instances(context.Background()); !slices.Equal(n, []int{101, 102}) {
		t.Errorf("instances: %v", n)
	}

	// Interrupted with both of a pair running: the one of the new version stays.
	version = "0.3.0"
	*w.host.units["safepit-gateway@2.service"] = *w.host.units["safepit-gateway@102.service"]
	delete(w.host.units, "safepit-gateway@102.service")
	w.host.units["safepit-gateway@1.service"] = &fakeUnit{active: true, program: w.lib("versions", "0.2.0", "sp")}
	w.host.calls = nil
	code, out, err = w.run("--from", rel)
	wantCode(t, code, 0, out, err)
	if n, _ := w.host.Instances(context.Background()); !slices.Equal(n, []int{2, 101}) {
		t.Errorf("instances: %v", n)
	}
	if !slices.Contains(w.host.calls, "stop safepit-gateway@1.service") || slices.Contains(w.host.calls, "start safepit-gateway@101.service") {
		t.Errorf("calls: %v", w.host.calls)
	}
}

// What a handover would end or cut is agreed to with a flag, which reaches the
// process that takes over.
func TestServerUpgradeHandoverOptions(t *testing.T) {
	w := newServerWorld(t, "0.1.0")
	w.host.blockers, w.host.old, w.host.ended = []blocker{{Sandbox: "sb9", Reason: "no jailer"}}, 2, map[string]string{"sb9": "stopped"}
	rel := w.release("0.2.0")
	code, out, err := w.run("--from", rel, "--allow-loss")
	wantCode(t, code, 1, out, err)
	wantErr(t, err, "--end-old")
	code, out, err = w.run("--from", rel, "--end-old")
	wantCode(t, code, 1, out, err)
	wantErr(t, err, "--allow-loss")
	code, out, err = w.run("--from", rel, "--end-old", "--allow-loss")
	wantCode(t, code, 0, out, err)
	if w.host.flags != "--allow-loss\n--end-old" {
		t.Errorf("flags: %q", w.host.flags)
	}

	// One that only has idle connections goes without a question, and clients may
	// delete a sandbox meanwhile.
	w = newServerWorld(t, "0.1.0")
	w.host.old, w.host.idle, w.host.lose = 2, true, 1
	code, out, err = w.run("--from", w.release("0.2.0"))
	wantCode(t, code, 0, out, err)
	if w.host.flags != "" {
		t.Errorf("flags: %q", w.host.flags)
	}
}

// Without a handover, on either side, it is a restart, after a question.
func TestServerUpgradeRestartWhenOneSideCannotHandOver(t *testing.T) {
	for name, set := range map[string]func(*serverWorld){
		"--store=file": func(w *serverWorld) { w.host.restart = "--store=file" },
		"is a version from before that": func(w *serverWorld) {
			w.write("migrate-check.old", "", 0o600)
		},
	} {
		w := newServerWorld(t, "0.1.0")
		set(w)
		code, out, err := w.run("--from", w.release("0.2.0"))
		wantCode(t, code, 1, out, err)
		if !strings.Contains(out, name) || len(w.host.calls) != 0 {
			t.Errorf("%s: %v\n%s", name, w.host.calls, out)
		}
	}
}

// /usr/local/bin/sp leads into the directory of a version: everybody on the
// machine runs it, also the one that is kept to go back to.
func TestServerUpgradeLeavesSpForEverybody(t *testing.T) {
	w := newServerWorld(t, "0.1.0")
	code, out, err := w.run("--from", w.release("0.2.0"))
	wantCode(t, code, 0, out, err)
	for _, v := range []string{"0.1.0", "0.2.0"} {
		for _, p := range []string{w.lib("versions", v), w.lib("versions", v, "sp")} {
			if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o755 {
				t.Errorf("%s: %v %v, want 0755", p, st.Mode(), err)
			}
		}
	}
}

// What still drains is said in a line that can be read.
func TestDescribeOld(t *testing.T) {
	until := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	got := describeOld([]oldProcess{{Version: "0.1.4", Until: until, Open: map[string]int{"exec": 2, "ssh": 1}}, {Version: "0.1.3", Until: until}})
	at := time.Now().Add(time.Hour).Local().Format("2006-01-02 15:04")
	if want := "0.1.4 has 1 ssh, 2 exec open, until " + at + " at most; 0.1.3 has only idle connections"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// Behind a load balancer the public URL may lead to another host, which has the
// version before: the process here is asked, at its own address.
func TestServerUpgradeProvesTheProcessHere(t *testing.T) {
	const listen = "https://127.0.0.1:8080"
	for name, c := range map[string]struct {
		public, own string
		want        endpoint
	}{
		"plain":                        {"http://safepit.example.com", "http://127.0.0.1:8080", endpoint{URL: "http://127.0.0.1:8080"}},
		"TLS at the load balancer":     {"https://safepit.example.com", "http://127.0.0.1:8080", endpoint{URL: "http://127.0.0.1:8080"}},
		"TLS here":                     {"https://safepit.example.com", listen, endpoint{URL: "https://safepit.example.com", Dial: "127.0.0.1:8080"}},
		"TLS here, on another port":    {"https://safepit.example.com:8443", listen, endpoint{URL: "https://safepit.example.com:8443", Dial: "127.0.0.1:8080"}},
		"TLS here, no name to compare": {"", listen, endpoint{URL: listen}},
		"a version that doesn't say":   {"http://localhost:8080", "", endpoint{URL: "http://localhost:8080"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newServerWorld(t, "0.1.0")
			w.write("etc/safepit/server.env", "SAFEPIT_DATA_DIR=/var/lib/safepit\nSAFEPIT_LISTEN=:8080\nSAFEPIT_PUBLIC_URL="+c.public+"\nSAFEPIT_RUNTIME=gvisor\n", 0o600)
			w.host.units[w.unit].url = c.own
			code, out, err := w.run("--from", w.release("0.2.0"))
			wantCode(t, code, 0, out, err)
			if len(w.host.asked) < 2 || w.host.proofs != 1 {
				t.Fatalf("asked %v, %d proofs", w.host.asked, w.host.proofs)
			}
			for _, at := range w.host.asked {
				if at != c.want {
					t.Errorf("asked %+v, want %+v", at, c.want)
				}
			}
		})
	}
}

// systemd says only that a reload failed. Why is in the journal, among what the
// server logs.
func TestHandoverSaysWhyItFailed(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	write("systemctl", "echo Job for $2 failed.; exit 1\n")
	write("journalctl", "echo 'level=INFO msg=before'; echo 'sp: no port is free'; echo 'level=INFO msg=after'\n")
	if err := (systemdHost{}).Handover(t.Context(), "u.service"); err == nil || err.Error() != "no port is free" {
		t.Errorf("%v", err)
	}
	write("journalctl", "exit 1\n")
	if err := (systemdHost{}).Handover(t.Context(), "u.service"); err == nil || !strings.Contains(err.Error(), "Job for u.service failed") {
		t.Errorf("without a journal: %v", err)
	}
	write("systemctl", "exit 0\n")
	if err := (systemdHost{}).Handover(t.Context(), "u.service"); err != nil {
		t.Error(err)
	}
}

// Its certificate is compared with the public name, though it is called at its
// own address.
func TestProbeKeepsTheNameOfTheCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Host+r.URL.Path)
	}))
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	replace(t, &probeRoots, pool)
	at := srv.Listener.Addr().String()
	code, body, err := systemdHost{}.Get(t.Context(), endpoint{URL: "https://example.com", Dial: at}, "/healthz")
	if err != nil || code != 200 || string(body) != "example.com/healthz" {
		t.Errorf("%d %q %v", code, body, err)
	}
	if _, _, err := (systemdHost{}).Get(t.Context(), endpoint{URL: "https://another.example.org", Dial: at}, "/healthz"); err == nil {
		t.Error("a certificate for another name was taken")
	}
}

// sp upgrade on a server names the command that upgrades it.
func TestUpgradeNamesServerUpgrade(t *testing.T) {
	in := installSP(t, "0.1.0")
	(&fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{"v0.2.0": release("v0.2.0")}}).serve(t)
	units := t.TempDir()
	upgradeUnitDirs = []string{units}
	os.WriteFile(filepath.Join(units, "safepit-server.service"), []byte("[Service]\nExecStart="+in.exe+" server\n"), 0o644)
	_, err := runUpgrade(t)
	wantErr(t, err, "sudo sp server upgrade")
	in.has(t, "0.1.0")
}

// sp server with flags is what it was; upgrade is a word of its own.
func TestServerUpgradeIsASubcommand(t *testing.T) {
	if !isServerUpgrade([]string{"upgrade", "--check"}) || isServerUpgrade([]string{"--listen", ":8080"}) || isServerUpgrade(nil) {
		t.Error("isServerUpgrade")
	}
	if _, err := parseServerUpgrade([]string{"v0.2.0", "--to-previous"}); err == nil {
		t.Error("a version and --to-previous were taken together")
	}
	if _, err := parseServerUpgrade([]string{"0.2"}); err == nil {
		t.Error("a version that is not one was taken")
	}
}

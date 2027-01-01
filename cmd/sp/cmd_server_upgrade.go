package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	sprelease "github.com/Danutu89/safepit/internal/release"
	"github.com/Danutu89/safepit/internal/templates"
)

// `sp server upgrade` gives the Safepit service of this machine another
// release while its sandboxes run (docs/design/UPGRADES.md, "sp server
// upgrade"). It checks, downloads to /usr/local/lib/safepit/versions/<v>/
// while the service runs, backs up the database, hands over through `systemctl
// reload`, installs the binary with a rename, and proves that the new version
// works. Nothing goes back by itself: --to-previous does, when somebody types
// it. Nothing looks for releases in the background.
//
// A run that is interrupted leaves what the next one goes on from: a partial
// download is removed, a stale next-version too, and a handover that happened
// is found from what runs.

const (
	// Exit codes besides 1: nothing was installed and the old process serves;
	// or the new version serves, and did not prove that it works.
	upgradeHandoverFailed = 3
	upgradeProofFailed    = 4

	keepVersions        = 3
	upgradeMinFree      = 1 << 30
	maxRuntimeArchive   = 256 << 20
	upgradeReadyTimeout = 2 * time.Minute
	upgradeDoneTimeout  = time.Minute
	// migrate --check exits with this when migrations are to run.
	migrationsPending = 3
)

// errNoLink is a running process that can't hand over: a version from before
// handovers, or one that doesn't answer.
var errNoLink = errors.New("the running process has no handover link")

// serverStatus is what `sp server status --json` prints (phase 2).
type serverStatus struct {
	Version   string            `json:"version"`
	PID       int               `json:"pid"`
	Since     string            `json:"since"`
	Old       []oldProcess      `json:"old"`
	Sandboxes map[string]int    `json:"sandboxes"`
	Ended     map[string]string `json:"ended"` // by themselves since it serves, and why
	Blockers  []blocker         `json:"blockers"`
	Restart   string            `json:"restart"` // why it can only be restarted
	URL       string            `json:"url"`     // of its gateway on this machine
}

type oldProcess struct {
	Version string         `json:"version"`
	PID     int            `json:"pid"`
	Until   string         `json:"until"`
	Open    map[string]int `json:"open"`
}

type blocker struct {
	Sandbox string `json:"sandbox"`
	Reason  string `json:"reason"`
}

// kept is how many sandboxes a process has, whatever their state but error.
func (s *serverStatus) kept() int {
	if s == nil {
		return 0
	}
	return s.Sandboxes["running"] + s.Sandboxes["paused"] + s.Sandboxes["hibernated"]
}

// handoverLink is what phase 2 gives a running service: its state, the
// handover (systemctl reload starts the binary that <data-dir>/next-version
// names, and ends with 0 only once that one owns everything), and the plain
// restart that is left without them.
type handoverLink interface {
	Status(ctx context.Context, unit, dataDir string) (*serverStatus, error)
	Handover(ctx context.Context, unit string) error
	Restart(ctx context.Context, unit string) error
}

// unitManager is what systemd does for an upgrade.
type unitManager interface {
	Active(ctx context.Context, unit string) bool
	// Instances are the numbers of the safepit-gateway@N that run.
	Instances(ctx context.Context) ([]int, error)
	CanReload(ctx context.Context, unit string) bool
	Start(ctx context.Context, unit string) error
	Stop(ctx context.Context, unit string) error
	Enable(ctx context.Context, unit string, on bool) error
	DaemonReload(ctx context.Context) error
	// Program is the real path of what the main process of unit runs.
	Program(ctx context.Context, unit string) (string, error)
}

// serverProbe asks the server itself.
type serverProbe interface {
	Get(ctx context.Context, at endpoint, path string) (status int, body []byte, err error)
	// Proof creates a sandbox, runs one command in it, and removes it.
	Proof(ctx context.Context, at endpoint, key string) error
}

// endpoint is a gateway as one process serves it.
type endpoint struct {
	URL string
	// Dial is the host:port to connect to, when that isn't the one of URL: the
	// name in URL is that of the certificate.
	Dial string
}

type serverHost interface {
	handoverLink
	unitManager
	serverProbe
}

type serverUpgrade struct {
	want                   string
	toPrevious, check, yes bool
	allowLoss, endOld      bool
	from, unitName         string

	host     serverHost
	root     string // a prefix of every path, for tests
	isRoot   func() bool
	free     func(path string) (int64, error)
	programs func() []string // the real paths of what runs on this machine
	machine  string          // x86_64 or aarch64
	keys     func() []ed25519.PublicKey
	ask      func(question string) bool // nil without a terminal
	backup   func(ctx context.Context, db, to string) error
	poll     time.Duration
	wait     time.Duration // how long readiness and the version may take
	// afterHandover is for tests: a run killed right after the handover.
	afterHandover func()

	svc *service
}

// service is the unit that is upgraded.
type service struct {
	kind      string // server, node or gateway
	unit      string // the unit, or the template of gateways
	unitFile  string // its file, in the release and in /etc/systemd/system
	env       map[string]string
	dataDir   string // real path
	instances []int
}

func isServerUpgrade(args []string) bool { return len(args) > 0 && args[0] == "upgrade" }

const serverUpgradeUsage = "usage: sp server upgrade [vX.Y.Z] [--to-previous] [--check] [--yes] [--allow-loss] [--end-old] [--from DIR|URL] [--unit NAME]"

func parseServerUpgrade(args []string) (*serverUpgrade, error) {
	fs := cliFlagSet("server upgrade")
	u := &serverUpgrade{}
	fs.BoolVar(&u.toPrevious, "to-previous", false, "go back to the version that ran before the last upgrade")
	fs.BoolVar(&u.check, "check", false, "only check and say what an upgrade would do, change nothing")
	fs.BoolVar(&u.yes, "yes", false, "agree to what a terminal would be asked: a restart that ends sandboxes, a database without a backup")
	fs.BoolVar(&u.allowLoss, "allow-loss", false, "go on when some sandboxes can't be handed over: they end")
	fs.BoolVar(&u.endOld, "end-old", false, "when two older processes still have connections open, end the oldest and cut them")
	fs.StringVar(&u.from, "from", "", "take the release from this `directory` or https URL, made by make release, instead of GitHub")
	fs.StringVar(&u.unitName, "unit", "", "the unit to upgrade: safepit-server, safepit-node or safepit-gateway (default: the one that runs)")
	fs.Usage = func() {
		fmt.Fprintln(cliErr, serverUpgradeUsage)
		fmt.Fprintln(cliErr, "Upgrades the Safepit service of this machine while its sandboxes run: it hands them over to")
		fmt.Fprintln(cliErr, "the new version, or says what a restart would end and asks first. Run it as root.")
		cliPrintDefaults(fs)
	}
	want, err := parseOneArg(fs, args)
	if err != nil {
		return nil, err
	}
	if want == "latest" {
		want = ""
	}
	if want = strings.TrimPrefix(want, "v"); want != "" && !versionPattern.MatchString(want) {
		return nil, errors.New("server upgrade: the version must look like v1.2.3 or v1.2.3-rc1")
	}
	if u.toPrevious && (want != "" || u.from != "") {
		return nil, errors.New("server upgrade: --to-previous takes no version and no --from: it goes back to the version kept on this machine")
	}
	u.want = want
	return u, nil
}

func cmdServerUpgrade(args []string) (int, error) {
	u, err := parseServerUpgrade(args)
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	syscall.Umask(0o022) // others run what is installed; what they may not read says so
	u.host = systemdHost{}
	u.isRoot = func() bool { return os.Geteuid() == 0 }
	u.free = freeBytesAt
	u.programs = runningPrograms
	u.machine = unameMachine()
	u.keys = releaseKeys
	if isTerminal(os.Stdin.Fd()) {
		u.ask = askTerminal
	}
	u.poll = 500 * time.Millisecond
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	return u.run(ctx)
}

func unameMachine() string {
	if goruntime.GOARCH == "arm64" {
		return "aarch64"
	}
	return "x86_64"
}

// askTerminal is a yes or no on the terminal; no is the default.
func askTerminal(q string) bool {
	fmt.Fprintf(cliErr, "%s [y/N] ", q)
	line, _ := bufio.NewReader(cliIn).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

func (u *serverUpgrade) path(p string) string { return filepath.Join(u.root, p) }
func (u *serverUpgrade) lib(p ...string) string {
	return filepath.Join(append([]string{u.path("/usr/local/lib/safepit")}, p...)...)
}
func (u *serverUpgrade) binSP() string { return u.path("/usr/local/bin/sp") }

func (u *serverUpgrade) note(format string, a ...any) { fmt.Fprintf(cliErr, format+"\n", a...) }

// run returns the exit code with the error.
func (u *serverUpgrade) run(ctx context.Context) (int, error) {
	if !u.isRoot() {
		return 1, errors.New("server upgrade: run it as root on the server: sudo sp server upgrade")
	}
	if u.wait == 0 {
		u.wait = upgradeReadyTimeout
	}
	if err := os.MkdirAll(u.lib("versions"), 0o755); err != nil {
		return 1, err
	}
	lock, err := os.OpenFile(u.lib(".upgrade.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return 1, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return 1, errors.New("server upgrade: another sp server upgrade runs on this machine")
	}
	// What a run that was killed left.
	left, _ := filepath.Glob(u.lib("versions", ".*.partial-*"))
	for _, p := range left {
		os.RemoveAll(p)
	}
	if free, err := u.free(u.lib()); err == nil && free < upgradeMinFree {
		return 1, fmt.Errorf("server upgrade: %d MiB free in %s; an upgrade needs %d MiB. Nothing was changed", free>>20, u.lib(), upgradeMinFree>>20)
	}
	if u.svc, err = u.findService(ctx); err != nil {
		return 1, err
	}
	next := filepath.Join(u.svc.dataDir, nextVersionFile)
	if _, err := os.Lstat(next); err == nil && !u.check {
		os.Remove(next)
		u.note("removed %s, which a run that stopped left", next)
	}

	installed, err := u.installedVersion(ctx)
	if err != nil {
		return 1, err
	}
	units := u.svc.units()
	statuses := make([]*serverStatus, len(units))
	for i, unit := range units {
		// None from a version from before handovers.
		statuses[i], _ = u.host.Status(ctx, unit, u.svc.dataDir)
	}
	running, err := u.runningVersions(ctx, statuses)
	if err != nil {
		return 1, err
	}

	// The release, in a directory of its own.
	target, dir, staged, err := u.release(ctx)
	if staged != "" {
		defer os.RemoveAll(staged)
	}
	if err != nil {
		return 1, err
	}
	upToDate := installed == target
	for _, v := range running {
		upToDate = upToDate && v == target
	}
	if upToDate {
		fmt.Fprintf(cliOut, "%s is already %s\n", u.svc.name(), target)
		return 0, nil
	}
	for _, v := range append(slices.Clone(running), installed) {
		if v == target {
			continue
		}
		if err := checkStep(v, target); err != nil {
			return 1, err
		}
	}
	from := installed
	way, why := "install", "" // all run the target already
	for i, unit := range units {
		if running[i] == target {
			continue
		}
		if way == "install" {
			way, from = "handover", running[i]
		}
		if why == "" {
			why = u.whyNoHandover(ctx, unit, statuses[i], filepath.Join(cmpOr(staged, dir), "sp"))
		}
	}
	if why != "" {
		if way = "restart"; u.svc.kind == "gateway" {
			way = "replicas"
		}
	}
	var st *serverStatus
	if u.svc.kind != "gateway" {
		st = statuses[0]
	}
	if way == "handover" {
		for i, st := range statuses {
			if running[i] == target {
				continue
			}
			if n := len(st.Old); n >= 2 && len(st.Old[n-1].Open) > 0 && !u.endOld {
				return 1, fmt.Errorf("server upgrade: two old processes still have connections open (%s). Wait until they end, or end the oldest and cut what it has with --end-old", describeOld(st.Old))
			}
			if len(st.Blockers) > 0 && !u.allowLoss {
				var b []string
				for _, x := range st.Blockers {
					b = append(b, x.Sandbox+": "+x.Reason)
				}
				return 1, fmt.Errorf("server upgrade: the running process can't hand over %s. Nothing was changed; --allow-loss goes on, and they end", strings.Join(b, "; "))
			}
		}
	}

	// Until it is renamed, the new sp is in staged.
	newSP := filepath.Join(cmpOr(staged, dir), "sp")
	rt, err := u.planRuntime(ctx, newSP)
	if err != nil {
		return 1, err
	}
	pending, store, err := u.migrationsPending(ctx, newSP)
	if err != nil {
		return 1, err
	}
	newSP = filepath.Join(dir, "sp")

	if u.check {
		u.report(cliOut, from, target, way, why, st, rt, pending)
		return 0, nil
	}
	if way == "restart" {
		u.note("%s can't hand over: %s.", u.svc.name(), why)
		u.note("A restart ends the sandboxes that run with gVisor, or with Firecracker without its jailer; " +
			"Firecracker VMs with the jailer are taken back by the new process, and hibernated sandboxes stay." + countOf(st))
		if !u.agree("Restart " + u.svc.unit + " with " + target + " now?") {
			return 1, fmt.Errorf("server upgrade: %s needs a restart, which may end sandboxes; nothing was changed. Run again with --yes when it suits you", u.svc.unit)
		}
	}
	if pending && store == "postgres" && !u.agree("Migrations of the database are to run. Is there a backup of it?") {
		return 1, errors.New("server upgrade: the database will be migrated; make a backup of it first, then run again with --yes. Nothing was changed")
	}

	// From here on things change.
	if staged != "" {
		if err := os.Rename(staged, dir); err != nil {
			return 1, err
		}
	}
	if err := u.keepInstalled(ctx, installed); err != nil {
		return 1, err
	}
	if err := u.installRuntime(ctx, rt); err != nil {
		return 1, err
	}
	if pending {
		if err := u.migrate(ctx, newSP, store, from); err != nil {
			rt.undo()
			return 1, err
		}
	}

	switch way {
	case "replicas":
		if code, err := u.replaceReplicas(ctx, target, installed, dir, running); err != nil {
			rt.undo()
			return code, err
		}
	case "handover":
		moved := 0
		for i, unit := range units {
			if running[i] == target {
				continue
			}
			if err := u.handover(ctx, unit, newSP); err != nil {
				if moved > 0 {
					return upgradeHandoverFailed, fmt.Errorf("server upgrade: the handover of %s to %s failed: %w. It serves on as before; %d other replicas run %s already. Nothing was installed: run this again", unit, target, err, moved, target)
				}
				rt.undo()
				return upgradeHandoverFailed, fmt.Errorf("server upgrade: the handover to %s failed: %w. Nothing was installed and the old process serves", target, err)
			}
			moved++
		}
		if u.afterHandover != nil {
			u.afterHandover()
		}
		if err := u.install(ctx, target, installed, dir); err != nil {
			return 1, err
		}
	case "install":
		u.note("%s runs %s already; installing it", u.svc.name(), target)
		if err := u.install(ctx, target, installed, dir); err != nil {
			return 1, err
		}
	case "restart":
		if err := u.install(ctx, target, installed, dir); err != nil {
			return 1, err
		}
		if err := u.host.Restart(ctx, u.svc.unit); err != nil {
			return upgradeProofFailed, fmt.Errorf("server upgrade: %s %s did not start again: %w. Nothing goes back by itself: see journalctl -u %s, and sudo sp server upgrade --to-previous", u.svc.unit, target, err, u.svc.unit)
		}
	}
	u.prune(target)
	u.templates(ctx, newSP, dir)

	after, err := u.prove(ctx, target, way, st)
	if err != nil {
		return upgradeProofFailed, fmt.Errorf("server upgrade: %s serves %s, but %w. Nothing goes back by itself: see journalctl -u %s; to go back: sudo sp server upgrade --to-previous", u.svc.name(), target, err, u.svc.unitPattern())
	}
	u.done(from, target, way, after)
	return 0, nil
}

func (s *service) name() string {
	if s.kind == "gateway" {
		return "safepit-gateway"
	}
	return strings.TrimSuffix(s.unit, ".service")
}

// units are the units that run.
func (s *service) units() []string {
	if s.kind != "gateway" {
		return []string{s.unit}
	}
	var units []string
	for _, n := range s.instances {
		units = append(units, gatewayUnit(n))
	}
	return units
}

// whyNoHandover says why what runs in unit can't hand over to newSP, "" when it
// can.
func (u *serverUpgrade) whyNoHandover(ctx context.Context, unit string, st *serverStatus, newSP string) string {
	switch {
	case !u.host.CanReload(ctx, unit):
		return unit + " has no ExecReload: it was installed before handovers"
	case st == nil:
		return "the process that runs is a version without the handover"
	case st.Restart != "":
		return st.Restart
	}
	if err := knowsHandover(ctx, newSP); err != nil {
		return err.Error()
	}
	return ""
}

func (s *service) unitPattern() string {
	if s.kind == "gateway" {
		return "'safepit-gateway@*'"
	}
	return s.unit
}

func (u *serverUpgrade) agree(q string) bool {
	if u.yes {
		return true
	}
	return u.ask != nil && u.ask(q)
}

func countOf(st *serverStatus) string {
	if st == nil {
		return ""
	}
	return fmt.Sprintf(" %d sandboxes run now.", st.Sandboxes["running"])
}

func describeOld(old []oldProcess) string {
	var s []string
	for _, o := range old {
		open := counts(o.Open)
		if open == "" {
			s = append(s, o.Version+" has only idle connections")
			continue
		}
		line := o.Version + " has " + open + " open"
		if t, err := time.Parse(time.RFC3339Nano, o.Until); err == nil && !t.IsZero() {
			line += ", until " + t.Local().Format("2006-01-02 15:04") + " at most"
		}
		s = append(s, line)
	}
	return strings.Join(s, "; ")
}

// checkStep refuses an upgrade that skips a minor version, up or down.
func checkStep(from, to string) error {
	if !versionPattern.MatchString(from) {
		return fmt.Errorf("server upgrade: the version that runs calls itself %q, which can't be compared with %s", from, to)
	}
	a, b := versionCore(from), versionCore(to)
	ok := a[0] == b[0] && max(a[1], b[1])-min(a[1], b[1]) <= 1 ||
		b[0] == a[0]+1 && b[1] == 0 || a[0] == b[0]+1 && a[1] == 0
	if !ok {
		return fmt.Errorf("server upgrade: %s -> %s would skip a minor version, which the versions don't promise to survive; go one minor version at a time. Nothing was changed", from, to)
	}
	return nil
}

func versionCore(v string) [2]int {
	core, _, _ := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	maj, _ := strconv.Atoi(parts[0])
	minor, _ := strconv.Atoi(parts[1])
	return [2]int{maj, minor}
}

// --- what runs here ---------------------------------------------------------------

func (u *serverUpgrade) findService(ctx context.Context) (*service, error) {
	kinds := map[string]*service{
		"server":  {kind: "server", unit: "safepit-server.service", unitFile: "safepit-server.service"},
		"node":    {kind: "node", unit: "safepit-node.service", unitFile: "safepit-node.service"},
		"gateway": {kind: "gateway", unit: "safepit-gateway@.service", unitFile: "safepit-gateway@.service"},
	}
	var found []*service
	if name := strings.TrimSuffix(u.unitName, ".service"); name != "" {
		k := strings.TrimPrefix(strings.TrimSuffix(name, "@"), "safepit-")
		s := kinds[k]
		if s == nil {
			return nil, fmt.Errorf("server upgrade: --unit is safepit-server, safepit-node or safepit-gateway, not %q", u.unitName)
		}
		found = append(found, s)
	} else {
		for _, k := range []string{"server", "node"} {
			if u.host.Active(ctx, kinds[k].unit) {
				found = append(found, kinds[k])
			}
		}
		if n, _ := u.host.Instances(ctx); len(n) > 0 {
			found = append(found, kinds["gateway"])
		}
	}
	switch len(found) {
	case 0:
		return nil, errors.New("server upgrade: no Safepit service runs here (safepit-server, safepit-node or safepit-gateway@N); for a binary alone, use sp upgrade")
	case 1:
	default:
		return nil, errors.New("server upgrade: several Safepit services run here; name the one to upgrade with --unit")
	}
	s := found[0]
	if s.kind == "gateway" {
		s.instances, _ = u.host.Instances(ctx)
		if len(s.instances) == 0 {
			return nil, errors.New("server upgrade: no safepit-gateway@N runs here")
		}
	} else if !u.host.Active(ctx, s.unit) {
		return nil, fmt.Errorf("server upgrade: %s does not run; start it, or upgrade the binary alone with install.sh", s.unit)
	}
	env, err := readEnvFile(u.path("/etc/safepit/" + s.kind + ".env"))
	if err != nil {
		return nil, err
	}
	s.env = env
	data := env["SAFEPIT_DATA_DIR"]
	if data == "" {
		data = "/var/lib/safepit"
		if s.kind == "node" {
			data = "/var/lib/safepit-node"
		}
	}
	s.dataDir = u.path(data)
	return s, nil
}

// readEnvFile reads KEY=value lines as systemd does for an EnvironmentFile.
func readEnvFile(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		env[strings.TrimSpace(k)] = v
	}
	return env, nil
}

// installedVersion is the version of /usr/local/bin/sp.
func (u *serverUpgrade) installedVersion(ctx context.Context) (string, error) {
	v, err := versionOf(ctx, u.binSP())
	if err != nil {
		return "", fmt.Errorf("server upgrade: %s does not run: %w", u.binSP(), err)
	}
	return v, nil
}

// runningVersions are the versions of the processes of the service.
func (u *serverUpgrade) runningVersions(ctx context.Context, statuses []*serverStatus) ([]string, error) {
	var vs []string
	for i, unit := range u.svc.units() {
		if st := statuses[i]; st != nil && st.Version != "" {
			vs = append(vs, st.Version)
			continue
		}
		v, err := u.unitVersion(ctx, unit)
		if err != nil {
			return nil, fmt.Errorf("server upgrade: which version %s runs: %w", unit, err)
		}
		vs = append(vs, v)
	}
	return vs, nil
}

func (u *serverUpgrade) unitVersion(ctx context.Context, unit string) (string, error) {
	p, err := u.host.Program(ctx, unit)
	if err != nil {
		return "", err
	}
	// The file of a version is in its directory.
	if rel, err := filepath.Rel(u.lib("versions"), p); err == nil && !strings.HasPrefix(rel, "..") {
		if v, _, ok := strings.Cut(rel, string(filepath.Separator)); ok && versionPattern.MatchString(v) {
			return v, nil
		}
	}
	return versionOf(ctx, p)
}

func gatewayUnit(n int) string { return fmt.Sprintf("safepit-gateway@%d.service", n) }

// --- the release ------------------------------------------------------------------

// release finds the version to install and the directory with its files. A
// download is in staged, which the caller renames to dir, or removes.
func (u *serverUpgrade) release(ctx context.Context) (target, dir, staged string, err error) {
	if u.toPrevious {
		b, err := os.ReadFile(u.lib("previous"))
		v := strings.TrimSpace(string(b))
		if err != nil || !versionPattern.MatchString(v) {
			return "", "", "", errors.New("server upgrade: no version before is kept on this machine; name one: sudo sp server upgrade v1.2.3")
		}
		dir = u.lib("versions", v)
		if _, err := os.Stat(filepath.Join(dir, "sp")); err != nil {
			return "", "", "", fmt.Errorf("server upgrade: %s is gone; name the version: sudo sp server upgrade v%s", dir, v)
		}
		return v, dir, "", nil
	}
	src, err := u.source(ctx)
	if err != nil {
		return "", "", "", err
	}
	if src.version != "" {
		if dir := u.lib("versions", src.version); hasFile(filepath.Join(dir, "sp")) {
			return src.version, dir, "", nil
		}
	}
	staged, err = newVersionDir(u.lib("versions"), cmpOr(u.want, "new"))
	if err != nil {
		return "", "", "", err
	}
	v, err := u.download(ctx, src, staged)
	if err != nil {
		return "", "", staged, err
	}
	dir = u.lib("versions", v)
	if hasFile(filepath.Join(dir, "sp")) {
		// Downloaded before, by a run that went on.
		os.RemoveAll(staged)
		return v, dir, "", nil
	}
	return v, dir, staged, nil
}

// newVersionDir is where the files of a version are put before it has its name.
// Everybody may read it: /usr/local/bin/sp leads there.
func newVersionDir(versions, v string) (string, error) {
	dir, err := os.MkdirTemp(versions, "."+v+".partial-")
	if err != nil {
		return "", err
	}
	return dir, os.Chmod(dir, 0o755)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func hasFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func (u *serverUpgrade) source(ctx context.Context) (*releaseSource, error) {
	switch {
	case u.from == "":
		return findRelease(ctx, u.want)
	case strings.HasPrefix(u.from, "https://") || strings.HasPrefix(u.from, "http://"):
		return releaseDirectory(u.from)
	}
	abs, err := filepath.Abs(u.from)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return nil, errors.New("server upgrade: --from is a directory made by make release, or an https URL of one")
	}
	return releaseDirectory("file://" + abs)
}

// download puts the binary of this machine, the checksums and the unit of the
// service in dir, all checked, and returns the version of the binary.
func (u *serverUpgrade) download(ctx context.Context, src *releaseSource, dir string) (string, error) {
	var sums bytes.Buffer
	if err := src.fetch(ctx, sprelease.SumsFile, &sums, maxSumsBytes); err != nil {
		return "", err
	}
	if err := checkSignature(ctx, src, sums.Bytes(), u.keys()); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, sprelease.SumsFile), sums.Bytes(), 0o644); err != nil {
		return "", err
	}
	asset := "safepit-linux-" + goruntime.GOARCH
	files := []struct{ name, to string }{{asset, "sp"}}
	if findSum(sums.String(), u.svc.unitFile) != "" {
		files = append(files, struct{ name, to string }{u.svc.unitFile, u.svc.unitFile})
	}
	for _, f := range files {
		sum := findSum(sums.String(), f.name)
		if sum == "" {
			return "", fmt.Errorf("%s has no %s (it is not in SHA256SUMS); nothing was changed", src.name, f.name)
		}
		if f.to == "sp" {
			u.note("downloading %s from %s", f.name, src.name)
		}
		var b bytes.Buffer
		if err := src.fetch(ctx, f.name, &b, maxBinaryBytes); err != nil {
			return "", err
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(b.Bytes())); got != sum {
			return "", fmt.Errorf("checksum mismatch for %s: expected %s, got %s; nothing was changed", f.name, sum, got)
		}
		if err := os.WriteFile(filepath.Join(dir, f.to), b.Bytes(), 0o755); err != nil {
			return "", err
		}
	}
	v, err := versionOf(ctx, filepath.Join(dir, "sp"))
	if err != nil {
		return "", fmt.Errorf("the downloaded %s does not run here: %w; nothing was changed", asset, err)
	}
	if want := cmpOr(src.version, u.want); want != "" && v != want {
		return "", fmt.Errorf("the downloaded %s says it is %q, not %s; nothing was changed", asset, v, want)
	}
	return v, nil
}

// keepInstalled puts a /usr/local/bin/sp that is not a link into a version
// directory yet, as install.sh leaves it, in its directory, and the unit that it
// runs with: --to-previous goes back to both. An older sp doesn't know what the
// unit of a newer one gives it.
func (u *serverUpgrade) keepInstalled(ctx context.Context, v string) error {
	dir := u.lib("versions", v)
	unit, unitErr := os.ReadFile(u.path("/etc/systemd/system/" + u.svc.unitFile))
	if unitErr != nil && !errors.Is(unitErr, os.ErrNotExist) {
		return unitErr
	}
	if hasFile(filepath.Join(dir, "sp")) {
		if to := filepath.Join(dir, u.svc.unitFile); unitErr == nil && !hasFile(to) {
			return writeFileAtomic(to, unit, 0o644)
		}
		return nil
	}
	b, err := os.ReadFile(u.binSP())
	if err != nil {
		return err
	}
	tmp, err := newVersionDir(u.lib("versions"), v)
	if err != nil {
		return err
	}
	err = os.WriteFile(filepath.Join(tmp, "sp"), b, 0o755)
	if err == nil && unitErr == nil {
		err = os.WriteFile(filepath.Join(tmp, u.svc.unitFile), unit, 0o644)
	}
	if err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	return nil
}

// --- the switch -------------------------------------------------------------------

func (u *serverUpgrade) handover(ctx context.Context, unit, newSP string) error {
	if err := writeNextVersion(u.svc.dataDir, newSP, app.TakeOptions{AllowLoss: u.allowLoss, EndOld: u.endOld}); err != nil {
		return err
	}
	defer os.Remove(filepath.Join(u.svc.dataDir, nextVersionFile))
	u.note("handing %s over to %s", unit, newSP)
	return u.host.Handover(ctx, unit)
}

// install points /usr/local/bin/sp at version v, keeps the one before as the
// way back, and installs the unit of v.
func (u *serverUpgrade) install(ctx context.Context, v, before, dir string) error {
	if err := u.link(v); err != nil {
		return err
	}
	if before != v {
		if err := writeFileAtomic(u.lib("previous"), []byte(before+"\n"), 0o644); err != nil {
			return err
		}
	}
	_, err := u.installUnit(ctx, dir)
	return err
}

func (u *serverUpgrade) link(v string) error {
	return replaceLink(u.binSP(), u.lib("versions", v, "sp"))
}

// replaceLink makes path a link to target with a rename: there is no moment
// without it.
func replaceLink(path, target string) error {
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".upgrade")
	os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// installUnit puts the unit file of the release in place when it differs, and
// returns what was there, to put it back.
func (u *serverUpgrade) installUnit(ctx context.Context, dir string) (old []byte, err error) {
	b, err := os.ReadFile(filepath.Join(dir, u.svc.unitFile))
	if err != nil {
		return nil, nil // a version kept from before, without its unit
	}
	path := u.path("/etc/systemd/system/" + u.svc.unitFile)
	old, err = os.ReadFile(path)
	if err == nil && bytes.Equal(old, b) {
		return nil, nil
	}
	if err := writeFileAtomic(path, b, 0o644); err != nil {
		return nil, err
	}
	return old, u.host.DaemonReload(ctx)
}

func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".upgrade"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// replaceReplicas is for gateways that can't hand over, of a version from before
// that. It starts a new replica beside each old one and stops the old one once
// the new one is ready. Each replica has two numbers that take turns, N
// and N+100: safepit-gateway@1 becomes @101, and @101 becomes @1 again. A run
// that was interrupted finds both of a pair running, and keeps the one of the
// new version.
func (u *serverUpgrade) replaceReplicas(ctx context.Context, target, before, dir string, running []string) (int, error) {
	oldUnit, err := u.installUnit(ctx, dir)
	if err != nil {
		return 1, err
	}
	if err := u.link(target); err != nil {
		return 1, err
	}
	undo := func() {
		u.link(before)
		if oldUnit != nil {
			writeFileAtomic(u.path("/etc/systemd/system/"+u.svc.unitFile), oldUnit, 0o644)
			u.host.DaemonReload(ctx)
		}
	}
	replaced := 0
	for i, n := range u.svc.instances {
		if running[i] == target {
			continue
		}
		m := partner(n)
		unit, newUnit := gatewayUnit(n), gatewayUnit(m)
		if u.host.Active(ctx, newUnit) {
			v, err := u.unitVersion(ctx, newUnit)
			if err != nil || v != target {
				undo()
				return 1, fmt.Errorf("server upgrade: %s and %s both run, and neither is %s; stop one of them first", unit, newUnit, target)
			}
		} else if err := u.host.Start(ctx, newUnit); err != nil {
			u.host.Stop(ctx, newUnit)
			if replaced == 0 {
				undo()
			}
			return upgradeHandoverFailed, fmt.Errorf("server upgrade: %s did not start: %w; %s serves on", newUnit, err, unit)
		}
		if err := u.waitReady(ctx, newUnit, target); err != nil {
			u.host.Stop(ctx, newUnit)
			if replaced == 0 {
				undo()
			}
			return upgradeHandoverFailed, fmt.Errorf("server upgrade: %s with %s %w; it was stopped, and %s serves on", newUnit, target, err, unit)
		}
		if err := errors.Join(u.host.Enable(ctx, newUnit, true), u.host.Enable(ctx, unit, false)); err != nil {
			return 1, err
		}
		u.note("%s is ready; %s drains and stops", newUnit, unit)
		if err := u.host.Stop(ctx, unit); err != nil {
			return 1, err
		}
		replaced++
	}
	if before != target {
		if err := writeFileAtomic(u.lib("previous"), []byte(before+"\n"), 0o644); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

func partner(n int) int {
	if n > 100 {
		return n - 100
	}
	return n + 100
}

func (u *serverUpgrade) waitReady(ctx context.Context, unit, target string) error {
	deadline := time.Now().Add(u.wait)
	for {
		if u.host.Active(ctx, unit) {
			// Its own word for the version, where it can say it: others may share the
			// port and answer in its place.
			st, _ := u.host.Status(ctx, unit, u.svc.dataDir)
			if st == nil || st.Version == target {
				if code, _, err := u.host.Get(ctx, u.at(st), "/readyz"); err == nil && code == 200 {
					return nil
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("was not ready (GET /readyz) within %v", u.wait)
		}
		if err := sleepCtx(ctx, u.poll); err != nil {
			return err
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		d = time.Millisecond
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// at is where to reach the gateway of the process that st is of. The public URL
// may lead to a load balancer, and from there to another host.
func (u *serverUpgrade) at(st *serverStatus) endpoint {
	if st == nil || st.URL == "" {
		return endpoint{URL: u.baseURL()}
	}
	own, err := url.Parse(st.URL)
	public := strings.TrimRight(u.svc.env["SAFEPIT_PUBLIC_URL"], "/")
	if err != nil || own.Scheme != "https" || !strings.HasPrefix(public, "https://") {
		return endpoint{URL: st.URL}
	}
	return endpoint{URL: public, Dial: own.Host}
}

// baseURL is where this machine reaches its gateway, as far as the
// configuration says.
func (u *serverUpgrade) baseURL() string {
	if p := strings.TrimRight(u.svc.env["SAFEPIT_PUBLIC_URL"], "/"); p != "" {
		return p
	}
	port := "8080"
	if l := u.svc.env["SAFEPIT_LISTEN"]; l != "" {
		if i := strings.LastIndex(l, ":"); i >= 0 {
			port = l[i+1:]
		}
	}
	return "http://127.0.0.1:" + port
}

// --- after ----------------------------------------------------------------------

// prune keeps the last versions, and every one that a process runs.
func (u *serverUpgrade) prune(target string) {
	entries, err := os.ReadDir(u.lib("versions"))
	if err != nil {
		return
	}
	var vs []string
	for _, e := range entries {
		if e.IsDir() && versionPattern.MatchString(e.Name()) {
			vs = append(vs, e.Name())
		}
	}
	slices.SortFunc(vs, func(a, b string) int { return compareVersions(b, a) })
	keep := map[string]bool{target: true}
	if b, err := os.ReadFile(u.lib("previous")); err == nil {
		keep[strings.TrimSpace(string(b))] = true
	}
	for _, v := range vs {
		if len(keep) >= keepVersions {
			break
		}
		keep[v] = true
	}
	used := u.programs()
	for _, v := range vs {
		if keep[v] {
			continue
		}
		dir := u.lib("versions", v)
		if slices.ContainsFunc(used, func(p string) bool { return strings.HasPrefix(p, dir+string(filepath.Separator)) }) {
			continue
		}
		os.RemoveAll(dir)
	}
}

// templates installs the templates of the release that sp template pull put
// here, when the release has others. selfhost.sh upgrades those it installed.
func (u *serverUpgrade) templates(ctx context.Context, newSP, dir string) {
	if u.svc.kind == "gateway" {
		return
	}
	sums, err := os.ReadFile(filepath.Join(dir, sprelease.SumsFile))
	if err != nil {
		return
	}
	rt := u.runtimeName()
	if rt == "" {
		return
	}
	d, err := templates.Open(u.svc.dataDir)
	if err != nil {
		return
	}
	arch := goruntime.GOARCH
	type pull struct{ name, file, sum string }
	var pulls []pull
	for _, name := range []string{"base", "coding-agent", "docker"} {
		file := name + "-rootfs-" + arch + ".tar.gz"
		sum := findSum(string(sums), file)
		st, err := d.State(name, rt)
		if err != nil || !st.Installed || sum == "" || st.Sum == sum {
			continue
		}
		if st.Selfhost && os.Getenv("SAFEPIT_SELFHOST") != "" {
			continue // selfhost.sh installs it next
		}
		if st.Selfhost {
			u.note("the release has another %s template; selfhost.sh installed the one here, so it stays: run that again to upgrade it, "+
				"or, where selfhost.sh doesn't upgrade (a server with TLS), give it to sp template pull: sudo sp template pull %s --take-over --data-dir %s", name, name, u.svc.dataDir)
			continue
		}
		if st.Sum == "" {
			u.note("the release has another %s template; something other than sp template pull installed the one here, so it stays: run that again to upgrade it", name)
			continue
		}
		pulls = append(pulls, pull{name, file, sum})
	}
	d.Close()
	for _, p := range pulls {
		args := []string{"template", "pull", p.name, "--data-dir", u.svc.dataDir, "--runtime", rt}
		if from := u.templateURL(p.file); from != "" {
			args = append(args, "--from", from, "--sha256", p.sum)
		}
		cmd := exec.CommandContext(ctx, newSP, args...)
		cmd.Stdout, cmd.Stderr = cliErr, cliErr
		if err := cmd.Run(); err != nil {
			u.note("the %s template was not upgraded (%v); to do it later: sudo sp template pull %s --data-dir %s", p.name, err, p.name, u.svc.dataDir)
		}
	}
}

// templateURL is where the file is in the release directory of this upgrade. It is
// empty for a release on GitHub, where the new sp finds its own templates.
func (u *serverUpgrade) templateURL(file string) string {
	switch {
	case u.from == "":
		if d := os.Getenv("SAFEPIT_DOWNLOAD_URL"); d != "" {
			return strings.TrimRight(d, "/") + "/" + file
		}
		return ""
	case strings.HasPrefix(u.from, "https://"):
		return strings.TrimRight(u.from, "/") + "/" + file
	}
	abs, _ := filepath.Abs(u.from)
	return filepath.Join(abs, file)
}

// prove checks that the new version serves: its version on /healthz, no
// sandbox that ended by itself since, and a new sandbox that runs one command.
func (u *serverUpgrade) prove(ctx context.Context, target, way string, before *serverStatus) (*serverStatus, error) {
	var after *serverStatus
	gateways := []endpoint{}
	if u.svc.kind == "gateway" {
		u.svc.instances, _ = u.host.Instances(ctx)
		for _, unit := range u.svc.units() {
			st, _ := u.host.Status(ctx, unit, u.svc.dataDir)
			if st != nil && st.Version != target {
				return nil, fmt.Errorf("%s runs %s, not %s", unit, st.Version, target)
			}
			if at := u.at(st); !slices.Contains(gateways, at) {
				gateways = append(gateways, at)
			}
		}
	} else {
		deadline, up := time.Now().Add(u.wait), false
		for {
			st, err := u.host.Status(ctx, u.svc.unit, u.svc.dataDir)
			if err == nil {
				after = st
				break
			}
			// A version from before handovers never answers that: once it serves,
			// there is little to wait for.
			if way == "restart" && u.svc.kind == "server" && !up && u.versionAt(ctx, u.at(nil)) == target {
				up = true
				if soon := time.Now().Add(statusSoon); soon.Before(deadline) {
					deadline = soon
				}
			}
			if time.Now().After(deadline) {
				break
			}
			if err := sleepCtx(ctx, u.poll); err != nil {
				return nil, err
			}
		}
		if way == "handover" && before != nil {
			if after == nil {
				return nil, errors.New("it does not answer sp server status")
			}
			// Their number says nothing: clients make and delete sandboxes meanwhile.
			// One that the new process could not take has stopped the handover.
			if len(after.Ended) > 0 && !u.allowLoss {
				ended := []string{}
				for _, id := range slices.Sorted(maps.Keys(after.Ended)) {
					ended = append(ended, fmt.Sprintf("%s (%s)", id, after.Ended[id]))
				}
				return after, fmt.Errorf("sandboxes ended since: %s", strings.Join(ended, ", "))
			}
		}
	}
	switch u.svc.kind {
	case "node":
		return after, nil
	case "server":
		gateways = append(gateways, u.at(after))
	}
	for _, at := range gateways {
		if err := u.proveVersion(ctx, at, target); err != nil {
			return after, err
		}
	}
	key := os.Getenv("SAFEPIT_API_KEY")
	if key == "" {
		b, _ := os.ReadFile(u.path("/etc/safepit/api-key"))
		key = strings.TrimSpace(string(b))
	}
	if key == "" {
		u.note("no API key in SAFEPIT_API_KEY or /etc/safepit/api-key: no test sandbox was started")
		return after, nil
	}
	for _, at := range gateways {
		if err := u.host.Proof(ctx, at, key); err != nil {
			return after, fmt.Errorf("a test sandbox failed: %w", err)
		}
	}
	return after, nil
}

// statusSoon is how long after it serves a server may take to answer sp server
// status.
const statusSoon = 5 * time.Second

// versionAt is the version on /healthz, "" without an answer.
func (u *serverUpgrade) versionAt(ctx context.Context, at endpoint) string {
	code, body, err := u.host.Get(ctx, at, "/healthz")
	var h struct{ Version string }
	if err != nil || code != 200 || json.Unmarshal(body, &h) != nil {
		return ""
	}
	return h.Version
}

func (u *serverUpgrade) proveVersion(ctx context.Context, at endpoint, target string) error {
	var seen string
	deadline := time.Now().Add(u.wait)
	for {
		if v := u.versionAt(ctx, at); v != "" {
			if seen = v; seen == target {
				return nil
			}
		}
		if time.Now().After(deadline) {
			if seen != "" {
				return fmt.Errorf("/healthz says %s, not %s", seen, target)
			}
			return errors.New("/healthz does not answer")
		}
		if err := sleepCtx(ctx, u.poll); err != nil {
			return err
		}
	}
}

func (u *serverUpgrade) report(w interface{ Write([]byte) (int, error) }, from, target, way, why string, st *serverStatus, rt *runtimePlan, pending bool) {
	fmt.Fprintf(w, "%s: %s -> %s\n", u.svc.name(), from, target)
	switch way {
	case "handover":
		fmt.Fprintf(w, "  way:        hand over with systemctl reload; nothing ends\n")
	case "install":
		fmt.Fprintf(w, "  way:        the new version runs already; only the binary is installed\n")
	case "restart":
		fmt.Fprintf(w, "  way:        restart (%s), after a question\n", why)
	case "replicas":
		fmt.Fprintf(w, "  way:        a new replica beside each one, which drains: %v (%s)\n", u.svc.instances, why)
	}
	if st != nil {
		fmt.Fprintf(w, "  sandboxes:  %d sandboxes\n", st.kept())
		if len(st.Old) > 0 {
			fmt.Fprintf(w, "  draining:   %s\n", describeOld(st.Old))
		}
	}
	if rt != nil && rt.download != "" {
		fmt.Fprintf(w, "  runtime:    %s %s\n", rt.name, rt.version)
	}
	if pending {
		fmt.Fprintf(w, "  database:   migrations to run, after a backup\n")
	}
}

func (u *serverUpgrade) done(from, target, way string, after *serverStatus) {
	how := map[string]string{"handover": "handed over", "install": "installed", "restart": "restarted", "replicas": "replicas replaced"}[way]
	line := fmt.Sprintf("upgraded %s: %s -> %s, %s", u.svc.name(), from, target, how)
	if after != nil {
		line += fmt.Sprintf("; %d sandboxes", after.kept())
		busy := slices.DeleteFunc(slices.Clone(after.Old), func(o oldProcess) bool { return len(o.Open) == 0 })
		if len(busy) > 0 {
			line += "; still draining: " + describeOld(busy)
		}
	}
	fmt.Fprintln(cliOut, line)
	fmt.Fprintln(cliOut, "to go back: sudo sp server upgrade --to-previous")
}

// --- the database -------------------------------------------------------------------

// migrationsPending asks the new sp. A version without sp migrate migrates when
// it starts: then SQLite is backed up all the same.
func (u *serverUpgrade) migrationsPending(ctx context.Context, newSP string) (pending bool, store string, err error) {
	if u.svc.kind == "node" {
		return false, "", nil
	}
	s := u.svc.env["SAFEPIT_STORE"]
	switch {
	case s == "" || strings.HasPrefix(s, "sqlite:"):
		store = "sqlite"
	case s == "postgres" || strings.HasPrefix(s, "postgres://") || strings.HasPrefix(s, "postgresql://"):
		store = "postgres"
	default:
		return false, "", nil
	}
	out, err := u.migrateCmd(ctx, newSP, store, "--check").CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return false, store, nil
	case errors.As(err, &exit) && exit.ExitCode() == migrationsPending:
		return true, store, nil
	case store == "postgres" && !strings.Contains(string(out), "unknown command"):
		return false, store, fmt.Errorf("server upgrade: whether the database needs migrations is not known: sp migrate --check says: %s. Nothing was changed", strings.TrimSpace(lastLines(string(out), 3)))
	}
	// No sp migrate: it migrates when it starts.
	return store == "sqlite" && hasFile(u.sqlitePath()), store, nil
}

// migrateCmd is sp migrate on the store of the service, which it has to be told:
// it doesn't read SAFEPIT_STORE.
func (u *serverUpgrade) migrateCmd(ctx context.Context, newSP, store string, args ...string) *exec.Cmd {
	dsn := "--store=postgres"
	if store == "sqlite" {
		dsn = "--store=sqlite:" + u.sqlitePath()
	}
	cmd := exec.CommandContext(ctx, newSP, append(append([]string{"migrate"}, args...), dsn)...)
	// The secrets of the store stay out of the arguments.
	cmd.Env = os.Environ()
	for k, v := range u.svc.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env, "SAFEPIT_DATA_DIR="+u.svc.dataDir)
	if s := u.svc.env["SAFEPIT_STORE"]; store == "postgres" && s != "postgres" {
		cmd.Env = append(cmd.Env, "SAFEPIT_DATABASE_URL="+s)
	}
	return cmd
}

func (u *serverUpgrade) sqlitePath() string {
	if p, ok := strings.CutPrefix(u.svc.env["SAFEPIT_STORE"], "sqlite:"); ok {
		return u.path(p)
	}
	return filepath.Join(u.svc.dataDir, "safepit.db")
}

func (u *serverUpgrade) migrate(ctx context.Context, newSP, store, from string) error {
	if store == "sqlite" {
		if !hasFile(u.sqlitePath()) {
			return nil
		}
		dir := filepath.Join(u.svc.dataDir, "backups")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		to := filepath.Join(dir, fmt.Sprintf("safepit-%s-%s.db", from, time.Now().UTC().Format("20060102T150405Z")))
		backup := u.backup
		if backup == nil {
			backup = backupSQLite
		}
		if err := backup(ctx, u.sqlitePath(), to); err != nil {
			return fmt.Errorf("server upgrade: the backup of the database failed: %w. Nothing was changed", err)
		}
		u.note("backed up the database to %s", to)
		// A server on its own migrates when it starts.
		return nil
	}
	out, err := u.migrateCmd(ctx, newSP, store).CombinedOutput()
	if err != nil {
		return fmt.Errorf("server upgrade: the migrations failed: %w: %s. Nothing else was changed", err, strings.TrimSpace(lastLines(string(out), 5)))
	}
	u.note("migrated the database")
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// --- runtimes ---------------------------------------------------------------------

// runtimePlan is the runtime that the new version pins, and the links that
// change for it.
type runtimePlan struct {
	name, version string
	dir           string   // /usr/local/lib/safepit/firecracker-v1.19.0
	links         []string // in /usr/local/bin
	download      string   // URL, when dir is not there yet
	digest        string
	before        map[string]string // the targets of the links before
	u             *serverUpgrade
}

func (u *serverUpgrade) runtimeName() string {
	switch rt := u.svc.env["SAFEPIT_RUNTIME"]; rt {
	case "firecracker", "gvisor":
		return rt
	case "", "auto":
		if _, err := os.Stat(u.path("/usr/local/bin/firecracker")); err == nil {
			return "firecracker"
		}
		if _, err := os.Stat(u.path("/usr/local/bin/runsc")); err == nil {
			return "gvisor"
		}
	}
	return ""
}

// planRuntime learns from the new sp which runtime it pins. Only links that
// point into /usr/local/lib/safepit are changed: a runtime installed otherwise
// is the operator's.
func (u *serverUpgrade) planRuntime(ctx context.Context, newSP string) (*runtimePlan, error) {
	if u.svc.kind == "gateway" {
		return nil, nil
	}
	name := u.runtimeName()
	if name == "" {
		return nil, nil
	}
	out, err := exec.CommandContext(ctx, newSP, "release", "pins", "--json").Output()
	if err != nil {
		return nil, nil // a version from before pins
	}
	var pins sprelease.Pins
	if err := json.Unmarshal(out, &pins); err != nil {
		return nil, fmt.Errorf("server upgrade: the new sp printed pins that can't be read: %w", err)
	}
	p := &runtimePlan{name: name, u: u, before: map[string]string{}}
	var pin sprelease.Runtime
	if name == "firecracker" {
		pin, p.links = pins.Firecracker, []string{"firecracker", "jailer"}
		p.dir = u.lib("firecracker-" + pin.Version)
	} else {
		pin, p.links = pins.GVisor, []string{"runsc"}
		p.dir = u.lib("gvisor-" + pin.Version)
	}
	if pin.Version == "" {
		return nil, nil
	}
	p.version = pin.Version
	for _, l := range p.links {
		target, err := os.Readlink(u.path("/usr/local/bin/" + l))
		if err != nil || !strings.HasPrefix(target, u.lib()+string(filepath.Separator)) {
			if hasFile(u.path("/usr/local/bin/" + l)) {
				u.note("keeping the %s in /usr/local/bin, which sp server upgrade did not install; this release pins %s %s", l, name, pin.Version)
			}
			return nil, nil
		}
		p.before[l] = target
	}
	if !runtimeComplete(p) {
		p.download, p.digest = pin.URL[u.machine], pin.Digest[u.machine]
		if p.download == "" || p.digest == "" {
			return nil, fmt.Errorf("server upgrade: the release pins no %s for %s", name, u.machine)
		}
	}
	return p, nil
}

func runtimeComplete(p *runtimePlan) bool {
	files := p.links
	if p.name == "gvisor" {
		files = []string{"runsc", "gvisor-bin"}
	}
	for _, f := range files {
		if _, err := os.Stat(filepath.Join(p.dir, f)); err != nil {
			return false
		}
	}
	return true
}

// installRuntime downloads the pinned runtime into a directory of its version,
// and points the links at it: the new process takes it, the old one keeps the
// files it resolved when it started.
func (u *serverUpgrade) installRuntime(ctx context.Context, p *runtimePlan) error {
	if p == nil {
		return nil
	}
	if p.download != "" {
		if err := u.downloadRuntime(ctx, p); err != nil {
			return err
		}
	}
	for _, l := range p.links {
		if err := replaceLink(u.path("/usr/local/bin/"+l), filepath.Join(p.dir, l)); err != nil {
			p.undo()
			return err
		}
	}
	return nil
}

func (p *runtimePlan) undo() {
	if p == nil {
		return
	}
	for l, target := range p.before {
		replaceLink(p.u.path("/usr/local/bin/"+l), target)
	}
}

func (u *serverUpgrade) downloadRuntime(ctx context.Context, p *runtimePlan) error {
	algo, want, _ := strings.Cut(p.digest, ":")
	h := map[string]func() hashWriter{"sha256": newSHA256, "sha512": newSHA512}[algo]
	if h == nil {
		return fmt.Errorf("server upgrade: the pin of %s has a digest of an unknown kind", p.name)
	}
	staged, err := os.MkdirTemp(u.lib(), "."+filepath.Base(p.dir)+".partial-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staged)
	archive := filepath.Join(staged, "archive")
	f, err := os.Create(archive)
	if err != nil {
		return err
	}
	sum := h()
	u.note("downloading %s %s", p.name, p.version)
	code, err := download(ctx, p.download, multiWriter(f, sum), maxRuntimeArchive)
	f.Close()
	if err == nil && code != 200 {
		err = fmt.Errorf("the server answered with HTTP %d", code)
	}
	if err != nil {
		return fmt.Errorf("server upgrade: failed to download %s %s: %w; nothing was changed", p.name, p.version, err)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != want {
		return fmt.Errorf("server upgrade: checksum mismatch for %s %s: expected %s, got %s; nothing was changed", p.name, p.version, want, got)
	}
	out := filepath.Join(staged, "out")
	if err := os.Mkdir(out, 0o755); err != nil {
		return err
	}
	if err := unpackRuntime(archive, out, p); err != nil {
		return fmt.Errorf("server upgrade: %s %s: %w; nothing was changed", p.name, p.version, err)
	}
	if !runtimeComplete(&runtimePlan{name: p.name, dir: out, links: p.links}) {
		return fmt.Errorf("server upgrade: the archive of %s %s lacks files; nothing was changed", p.name, p.version)
	}
	os.RemoveAll(p.dir) // incomplete
	return os.Rename(out, p.dir)
}

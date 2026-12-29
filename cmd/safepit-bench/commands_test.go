package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// With this in its environment the test binary is safepit-bench.
const asBench = "SAFEPIT_TEST_BENCH"

// benchCmd is safepit-bench as a process of its own.
func benchCmd(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, args...)
	cmd.Env = append(os.Environ(), asBench+"=1", "GORACE=atexit_sleep_ms=0")
	return cmd
}

// saved writes a report with one scenario to a file.
func saved(t *testing.T, name string, change func(r *report), p50 ...float64) string {
	t.Helper()
	res := &result{Name: "exec/true-c1", Ops: 10 * len(p50)}
	for _, v := range p50 {
		res.Rounds = append(res.Rounds, map[string]float64{"p50_ms": v})
	}
	r := &report{Schema: 1, Commit: "abc", Runtime: "local", Store: "sqlite", Rounds: len(p50), Results: []*result{res}}
	if change != nil {
		change(r)
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCompareCommand(t *testing.T) {
	old, slow := saved(t, "old", nil, 1, 1, 1, 1), saved(t, "slow", nil, 2, 2, 2, 2)
	var out strings.Builder
	if err := cmdCompare([]string{old, slow}, &out); err != nil || !strings.Contains(out.String(), vWorse) || strings.Contains(out.String(), "WARNING") {
		t.Errorf("%v:\n%s", err, out.String())
	}
	if err := cmdCompare([]string{"-fail", old, slow}, io.Discard); err == nil || err.Error() != "1 metrics are worse" {
		t.Errorf("-fail: %v", err)
	}
	if err := cmdCompare([]string{"-fail", slow, old}, io.Discard); err != nil {
		t.Errorf("-fail when it got better: %v", err)
	}
	// Under the tolerance it is the same, which only -all shows.
	out.Reset()
	if err := cmdCompare([]string{"-fail", "-tolerance", "150", old, slow}, &out); err != nil || strings.Contains(out.String(), vWorse) || !strings.Contains(out.String(), "1 metrics are the same") {
		t.Errorf("-tolerance: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := cmdCompare([]string{"-all", "-tolerance", "150", old, slow}, &out); err != nil || !strings.Contains(out.String(), vSame) {
		t.Errorf("-all: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := cmdCompare([]string{"-metrics", "ops_s", old, slow}, &out); err != nil || strings.Contains(out.String(), "exec/true-c1") {
		t.Errorf("-metrics: %v\n%s", err, out.String())
	}
	out.Reset()
	other := saved(t, "other", func(r *report) { r.Machine.CPUs = 64 }, 1, 1, 1, 1)
	if err := cmdCompare([]string{old, other}, &out); err != nil || !strings.Contains(out.String(), "WARNING: different setups") {
		t.Errorf("another machine: %v\n%s", err, out.String())
	}
	for _, args := range [][]string{{old}, {old, slow, slow}, {old, "none"}, {"none", old}} {
		if err := cmdCompare(args, io.Discard); err == nil {
			t.Errorf("compared %q", args)
		}
	}
}

func TestLoadPooled(t *testing.T) {
	a := saved(t, "a", nil, 1, 2)
	b := saved(t, "b", func(r *report) {
		r.Results[0].Errors = 1
		r.Results = append(r.Results, &result{Name: "only/here", Ops: 1})
	}, 3)
	r, err := loadPooled(a + "," + b)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Results) != 2 || r.Results[1].Name != "only/here" {
		t.Fatalf("results %+v", r.Results)
	}
	if got := r.Results[0]; got.Ops != 30 || got.Errors != 1 || median(got.values("p50_ms")) != 2 || len(got.Rounds) != 3 {
		t.Errorf("pooled %+v", got)
	}
	for name, change := range map[string]func(*report){
		"runtime": func(r *report) { r.Runtime = "gvisor" }, "store": func(r *report) { r.Store = "postgres" }, "commit": func(r *report) { r.Commit = "def" },
	} {
		if _, err := loadPooled(a + "," + saved(t, "c", change, 1)); err == nil || !strings.Contains(err.Error(), "cannot be pooled") {
			t.Errorf("another %s: %v", name, err)
		}
	}
	if _, err := loadReport(saved(t, "d", func(r *report) { r.Schema = 2 }, 1)); err == nil || !strings.Contains(err.Error(), "schema 2") {
		t.Errorf("another schema: %v", err)
	}
	junk := filepath.Join(t.TempDir(), "junk")
	if err := os.WriteFile(junk, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadReport(junk); err == nil || !strings.Contains(err.Error(), junk) {
		t.Errorf("no JSON: %v", err)
	}
}

func TestShowCommand(t *testing.T) {
	path := saved(t, "r", func(r *report) { r.Results[0].Errors, r.Results[0].FirstErr = 2, "it broke" }, 100, 200, 300)
	var out strings.Builder
	if err := cmdShow([]string{path}, &out); err != nil {
		t.Fatal(err)
	}
	// The median, the spread of the rounds, and - for what was not measured.
	var row []string
	for line := range strings.Lines(out.String()) {
		if f := strings.Fields(line); len(f) > 4 && f[0] == "exec/true-c1" {
			row = f
		}
	}
	if len(row) < 6 || strings.Join(row[1:6], " ") != "30 2 200 100 -" {
		t.Errorf("row %q in\n%s", row, out.String())
	}
	if !strings.Contains(out.String(), "exec/true-c1: 2 errors, first: it broke") {
		t.Errorf("no error in\n%s", out.String())
	}
	for _, args := range [][]string{nil, {path, path}, {path + ".none"}} {
		if err := cmdShow(args, io.Discard); err == nil {
			t.Errorf("showed %q", args)
		}
	}
}

func TestNumbers(t *testing.T) {
	for v, want := range map[float64]string{123.4: "123", 12.34: "12.3", 1.234: "1.23", 0: "0.00", .1234: "0.123", -250: "-250"} {
		if got := num(v); got != want {
			t.Errorf("%v is %s, want %s", v, got, want)
		}
	}
	if spread(nil) != 0 || spread([]float64{0, 0}) != 0 || spread([]float64{1, 2, 3}) != 100 || percentile(nil, .5) != 0 {
		t.Error("the spread or a percentile of nothing")
	}
}

// Mistakes in the flags are found before a server starts.
func TestRunRefuses(t *testing.T) {
	t.Setenv("SAFEPIT_BENCH_POSTGRES", "")
	t.Setenv("TMPDIR", t.TempDir())
	for want, args := range map[string][]string{
		"unknown runtime":     {"-runtime", "docker"},
		"unknown group":       {"-groups", "life,none"},
		"error parsing regex": {"-only", "("},
		"invalid character":   {"-seeds", "1,x"},
		"after array element": {"-c", "1 2"},
		"no such file":        {"-dir", filepath.Join(t.TempDir(), "none")},
	} {
		if err := cmdRun(args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", args, err, want)
		}
	}
	if left, _ := os.ReadDir(os.Getenv("TMPDIR")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestVersionFromTheEnvironment(t *testing.T) {
	t.Setenv("SAFEPIT_BENCH_COMMIT", "cafe")
	if commit, dirty := version(); commit != "cafe" || dirty {
		t.Errorf("%s, %v", commit, dirty)
	}
}

// The error of a bad DSN must not repeat it: there is a password in it.
func TestWithDatabase(t *testing.T) {
	if got, err := withDatabase("postgres://u:pw@db:5432/safepit?sslmode=disable", "x"); err != nil || got != "postgres://u:pw@db:5432/x?sslmode=disable" {
		t.Errorf("%s, %v", got, err)
	}
	if _, err := withDatabase("postgres://u:pw@[db/safepit", "x"); err == nil || strings.Contains(err.Error(), "pw") {
		t.Errorf("err = %v", err)
	}
	if _, _, err := freshDatabase(t.Context(), "postgres://u:pw@[db/safepit"); err == nil || strings.Contains(err.Error(), "pw") {
		t.Errorf("err = %v", err)
	}
	if _, _, err := freshDatabase(t.Context(), "postgres://u:pw@127.0.0.1:1/safepit?connect_timeout=5"); err == nil || strings.Contains(err.Error(), "pw") {
		t.Errorf("a server that is not there: %v", err)
	}
}

func TestMainCommands(t *testing.T) {
	report := saved(t, "r", nil, 1)
	for name, tc := range map[string]struct {
		args   []string
		code   int
		stdout string
		stderr string
	}{
		"nothing":         {nil, 2, "", "safepit-bench run [flags]"},
		"unknown":         {[]string{"walk"}, 2, "", "safepit-bench run [flags]"},
		"an error":        {[]string{"show"}, 1, "", "safepit-bench: show: one report expected"},
		"compare refuses": {[]string{"compare", report}, 1, "", "safepit-bench: compare: two reports expected"},
		"run refuses":     {[]string{"run", "-runtime", "docker"}, 1, "", `safepit-bench: unknown runtime "docker"`},
		"serve refuses":   {[]string{"serve", "-root-ca", report + ".none"}, 1, "", "no such file"},
		"show":            {[]string{"show", report}, 0, "exec/true-c1", ""},
	} {
		var stdout, stderr strings.Builder
		cmd := benchCmd(t, tc.args...)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		_ = cmd.Run()
		if cmd.ProcessState.ExitCode() != tc.code || !strings.Contains(stdout.String(), tc.stdout) || !strings.Contains(stderr.String(), tc.stderr) {
			t.Errorf("%s: %v\nstdout %s\nstderr %s", name, cmd.ProcessState, stdout.String(), stderr.String())
		}
	}
}

// guestOut runs "guest" in this process and returns what it printed.
func guestOut(t *testing.T, args ...string) guestSamples {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	err = cmdGuest(args)
	os.Stdout = old
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	var s guestSamples
	if err := json.NewDecoder(bufio.NewReader(r)).Decode(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestGuestClient(t *testing.T) {
	old := target
	t.Cleanup(func() { target = old })
	target.url = ""
	if err := startTarget(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	url := target.url
	if err := startTarget("/none"); err != nil || target.url != url {
		t.Errorf("a second start: %v, %s", err, target.url)
	}
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1") // nobody is there
	s := guestOut(t, "-direct", "-fresh", "-url", url+"/small", "-n", "5", "-budget", "1m")
	if len(s.Micros) != 5 || s.Bytes != 5*3 || s.Errors != 0 || s.WallUs <= 0 {
		t.Errorf("5 requests: %+v", s)
	}
	// At least 3, whatever the budget.
	if s := guestOut(t, "-direct", "-url", url+"/big", "-n", "10", "-budget", "1ns"); len(s.Micros) != 3 || s.Bytes != 3*egressBody {
		t.Errorf("no budget: %+v", s)
	}
	if s := guestOut(t, "-direct", "-url", url+"/none", "-n", "2"); s.Errors != 2 || len(s.Micros) != 0 || s.FirstErr != "status 404 Not Found" {
		t.Errorf("a page that is not there: %+v", s)
	}
	if s := guestOut(t, "-url", url+"/small", "-n", "1"); s.Errors != 1 || !strings.Contains(s.FirstErr, "127.0.0.1:1") {
		t.Errorf("without -direct it goes to the proxy: %+v", s)
	}
	t.Setenv("HTTPS_PROXY", "http://[")
	if err := cmdGuest([]string{"-url", url}); err == nil {
		t.Error("used a proxy that is no URL")
	}
}

// A server that does not start is an error with its reason on stderr, not a
// benchmark that waits.
func TestStartProcFails(t *testing.T) {
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	begin := time.Now()
	_, err := startProc(serveConfig{Role: "none", Runtime: "local", DataDir: t.TempDir(), Listen: loopback})
	if err == nil || !strings.Contains(err.Error(), "the server did not start") {
		t.Errorf("err = %v", err)
	}
	if time.Since(begin) > 50*time.Second {
		t.Error("it waited for the server that had ended")
	}
}

// What a server process answers beside the product, and that it ends with its
// parent.
func TestServeProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	dir, err := os.MkdirTemp("", "spb") // short, for the sockets
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	p, err := startProc(serveConfig{Role: "all", Runtime: "local", DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "db"), Listen: loopback, BlockProfile: true})
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = p.stop()
		}
	}()
	if p.URL == "" || p.Key == "" || p.Debug == "" {
		t.Fatalf("ready line %+v", p.ready)
	}
	if _, err := getBody(p.Debug + "/cpu/start"); err != nil {
		t.Fatal(err)
	}
	// A second one is refused and doesn't touch the first.
	if _, err := getBody(p.Debug + "/cpu/start"); err == nil || !strings.Contains(err.Error(), "409") {
		t.Errorf("a second profile: %v", err)
	}
	if b, err := getBody(p.Debug + "/cpu/stop"); err != nil || len(b) == 0 {
		t.Errorf("the profile has %d bytes, %v", len(b), err)
	}
	s := &server{procs: []*serverProc{p, p}, dataDir: dir}
	if c, err := s.usage(true); err != nil || c.Mallocs == 0 || c.Goroutines < 2 {
		t.Errorf("counters %+v, %v", c, err)
	}

	// The profiles of a phase, before and after it, of each process.
	profiles := t.TempDir()
	profiler{profiles, &server{procs: []*serverProc{p}}}.start("phase")()
	for _, name := range []string{"phase.0.cpu.pb.gz", "phase.0.allocs.before.pb.gz", "phase.0.allocs.pb.gz", "phase.0.block.pb.gz", "phase.0.mutex.pb.gz"} {
		if fi, err := os.Stat(filepath.Join(profiles, name)); err != nil || fi.Size() == 0 {
			t.Errorf("%s: %v", name, err)
		}
	}

	stopped = true
	if err := p.stop(); err != nil {
		t.Errorf("the end: %v", err)
	}
	if _, err := http.Get(p.URL + "/healthz"); err == nil {
		t.Error("the server is still there after its stdin closed")
	}
	if _, err := s.usage(false); err == nil {
		t.Error("counters of a server that is gone")
	}
	b := &bench{srv: s}
	if b.reading().ok {
		t.Error("a reading of a server that is gone")
	}
	if _, err := b.readyVMs(); err == nil {
		t.Error("ready VMs of a server that is gone")
	}
	if err := b.awaitReady(t.Context(), 512, 1); err == nil {
		t.Error("awaited ready VMs of a server that is gone")
	}
}

// parallel reports every failure, not the first.
func TestParallel(t *testing.T) {
	a, b := errors.New("a"), errors.New("b")
	if err := parallel(3, func(i int) error { return []error{a, nil, b}[i] }); !errors.Is(err, a) || !errors.Is(err, b) {
		t.Errorf("err = %v", err)
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/client"
)

type options struct {
	runtime  string
	rounds   int
	budget   time.Duration
	only     *regexp.Regexp
	groups   []string
	base     string // where data directories go
	assets   string // vmlinux and templates/
	noJailer bool
	postgres string
	profile  string
	memory   int
	dataMiB  int
	batch    int
	forks    int
	conc     []int
	seeds    []int
}

func cmdRun(args []string) error {
	var o options
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	fs.StringVar(&o.runtime, "runtime", "local", "local | gvisor | firecracker")
	out := fs.String("o", "", "JSON report to write (default: only the table)")
	fs.IntVar(&o.rounds, "rounds", 5, "independent rounds, each on fresh servers; with fewer than 4, compare cannot prove a difference")
	fs.DurationVar(&o.budget, "budget", 200*time.Millisecond, "time per repeating scenario and round")
	only := fs.String("only", "", "regexp of the scenarios to measure")
	groups := fs.String("groups", "", "comma-separated, of "+strings.Join(groupNames(), " ")+" (default: those marked so in docs/PERFORMANCE.md)")
	fs.StringVar(&o.base, "dir", "", "existing directory for the data directories; keep it short (default: a temporary one)")
	fs.StringVar(&o.assets, "assets", "", "directory with templates/ and, for Firecracker, vmlinux")
	fs.BoolVar(&o.noJailer, "no-jailer", false, "Firecracker without its jailer")
	note := fs.String("note", "", "free text kept in the report")
	fs.StringVar(&o.profile, "profile", "", "directory for CPU, allocation, block and mutex profiles of every scenario; do not compare such timings")
	fs.IntVar(&o.memory, "memory", 0, "MiB per sandbox (default 512; 256 on Firecracker)")
	fs.IntVar(&o.dataMiB, "data", 100, "MiB of incompressible files in the sandbox of the -data scenarios")
	fs.IntVar(&o.batch, "batch", 0, "sandboxes per create scenario (default 20 local, 5 gvisor, 2 firecracker)")
	fs.IntVar(&o.forks, "forks", 0, "forks at the same time (default 8 local, 4 gvisor, 2 firecracker)")
	seeds := fs.String("seeds", "10,1000,10000", "sandboxes in the store, ascending, in the control scenarios")
	conc := fs.String("c", "1,10,100", "callers at the same time")
	fs.Parse(args)
	// From the environment, because it holds a password.
	o.postgres = os.Getenv("SAFEPIT_BENCH_POSTGRES")
	var err error
	if o.only, err = regexp.Compile(*only); err != nil {
		return err
	}
	if err := errors.Join(json.Unmarshal([]byte("["+*seeds+"]"), &o.seeds), json.Unmarshal([]byte("["+*conc+"]"), &o.conc)); err != nil {
		return err
	}
	batch, forks, memory := 20, 8, 512
	switch o.runtime {
	case "local":
	case "gvisor":
		batch, forks = 5, 4
	case "firecracker":
		batch, forks, memory = 2, 2, 256
	default:
		return fmt.Errorf("unknown runtime %q", o.runtime)
	}
	for _, d := range []struct {
		to  *int
		def int
	}{{&o.batch, batch}, {&o.forks, forks}, {&o.memory, memory}} {
		if *d.to == 0 {
			*d.to = d.def
		}
	}
	for _, g := range allGroups() {
		if *groups == "" && g.byDefault(&o) {
			o.groups = append(o.groups, g.name)
		}
	}
	if *groups != "" {
		o.groups = strings.Split(*groups, ",")
	}
	for _, name := range o.groups {
		if !slices.Contains(groupNames(), name) {
			return fmt.Errorf("unknown group %q", name)
		}
	}
	if o.base == "" {
		// Short, because the runtimes put Unix sockets below it.
		if o.base, err = os.MkdirTemp("", "spb"); err != nil {
			return err
		}
		defer os.RemoveAll(o.base)
	}
	if o.profile != "" {
		if err := os.MkdirAll(o.profile, 0o755); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	rep := &report{
		Schema: 1, Started: time.Now().UTC(), Runtime: o.runtime, Store: "sqlite",
		Rounds: o.rounds, Budget: o.budget.String(), Note: *note,
		Machine: machine{OS: goruntime.GOOS, Arch: goruntime.GOARCH, CPUs: goruntime.GOMAXPROCS(0),
			Model: cpuModel(), Memory: memTotal(), Go: goruntime.Version()},
	}
	rep.Commit, rep.Dirty = version()
	if o.postgres != "" {
		rep.Store = "postgres"
	}
	for round := range o.rounds {
		b := &bench{opts: &o, rep: rep, round: round}
		if err := b.machine(ctx); err != nil {
			return err
		}
		// Groups within rounds and not rounds within groups: a slow minute of
		// the machine then touches one round of everything, not all of one.
		for _, g := range allGroups() {
			if !slices.Contains(o.groups, g.name) {
				continue
			}
			start := time.Now()
			if err := b.group(ctx, g); err != nil {
				return fmt.Errorf("%s: %w", g.name, err)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "round %d/%d %-10s %6.1fs  load %.1f\n", round+1, o.rounds, g.name, time.Since(start).Seconds(), loadAvg())
		}
	}
	rep.TookSec = time.Since(rep.Started).Seconds()
	show(rep, os.Stdout)
	if *out == "" {
		return nil
	}
	raw, err := json.MarshalIndent(rep, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(*out, append(raw, '\n'), 0o644)
}

// version is the commit this binary, and so the server, was built from.
func version() (commit string, dirty bool) {
	// For builds that do not see the repository.
	if commit = os.Getenv("SAFEPIT_BENCH_COMMIT"); commit != "" {
		return commit, false
	}
	commit = "unknown"
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				commit = s.Value[:min(len(s.Value), 12)]
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
	}
	return commit, dirty
}

// bench is one round.
type bench struct {
	opts  *options
	rep   *report
	round int
	// The rest is of the group that runs.
	prefix string
	dsn    string // of the store
	srv    *server
	hc     *http.Client
	c      *client.Client
}

type group struct {
	name string
	// optional groups run only when named.
	optional func(*options) bool
	// setup changes how the server is started.
	setup func(*bench, *serveConfig) error
	// split starts the gateway and the node as two processes, which speak over
	// a "tunnel" or "direct".
	split string
	run   func(context.Context, *bench) error
}

func (g group) byDefault(o *options) bool { return g.optional == nil || !g.optional(o) }

func (b *bench) group(ctx context.Context, g group) (err error) {
	dir, err := os.MkdirTemp(b.opts.base, "d")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if b.opts.assets != "" {
		for _, name := range []string{"templates", "vmlinux"} {
			if err := os.Symlink(filepath.Join(b.opts.assets, name), filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	}
	c := serveConfig{Role: "all", Runtime: b.opts.runtime, DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "safepit.db"),
		Listen: loopback, NoJailer: b.opts.noJailer, BlockProfile: b.opts.profile != ""}
	if b.opts.postgres != "" {
		dsn, drop, err := freshDatabase(ctx, b.opts.postgres)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, drop()) }()
		c.Store = dsn
	}
	if g.setup != nil {
		if err := g.setup(b, &c); err != nil {
			return err
		}
	}
	b.prefix, b.dsn, b.srv = g.name+"/", c.Store, &server{dataDir: dir}
	defer func() { err = errors.Join(err, b.srv.stop()) }()
	first := c
	if g.split != "" {
		first.Role = "gateway"
	}
	p, err := startProc(first)
	if err != nil {
		return err
	}
	b.srv.procs, b.srv.ready = append(b.srv.procs, p), p.ready
	if g.split != "" {
		c.Role, c.GatewayURL, c.JoinToken, c.Store = "node", p.URL, p.JoinToken, ""
		if g.split == "direct" {
			if c.Listen, err = freeAddr(); err != nil {
				return err
			}
			c.AdvertiseURL = "http://" + c.Listen
		}
		p, err := startProc(c)
		if err != nil {
			return err
		}
		b.srv.procs = append(b.srv.procs, p)
	}
	// Enough idle connections for every caller: the benchmark measures the
	// server, not its own dials.
	tr := &http.Transport{MaxIdleConns: 512, MaxIdleConnsPerHost: 512, DisableCompression: true}
	defer tr.CloseIdleConnections()
	b.hc = &http.Client{Transport: tr, Timeout: 5 * time.Minute}
	if b.c, err = b.client(b.srv.Key); err != nil {
		return err
	}
	return g.run(ctx, b)
}

// client never retries: a retry would hide an error in a slow sample.
func (b *bench) client(key string) (*client.Client, error) {
	return client.New(client.Config{BaseURL: b.srv.URL, APIKey: key, HTTPClient: b.hc, MaxRetries: -1})
}

// load says how a phase runs.
type load struct {
	callers int // at the same time; 0 is 1
	fixed   int // exactly this many operations; 0: as many as fit the budget
	bytes   int // moved per operation, for the throughput
}

// phase calls fn over and over and records what it took. fn gets the number
// of the operation; one that fails counts as an error and gives no sample.
func (b *bench) phase(ctx context.Context, name string, l load, fn func(ctx context.Context, i int) error) {
	if !b.wanted(name) && l.fixed == 0 {
		return // the fixed ones make what the next ones need
	}
	l.callers = max(l.callers, 1)
	least := 3 * l.callers // so that slow operations have samples too
	b.measure(name, l.bytes, func() (samples []time.Duration, failed int, first error) {
		var (
			mu   sync.Mutex
			next atomic.Int64
			wg   sync.WaitGroup
		)
		begin := time.Now()
		for range l.callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ctx.Err() == nil {
					i := int(next.Add(1)) - 1
					if l.fixed > 0 && i >= l.fixed || l.fixed == 0 && i >= least && time.Since(begin) > b.opts.budget {
						return
					}
					start := time.Now()
					err := fn(ctx, i)
					took := time.Since(start)
					mu.Lock()
					if err == nil {
						samples = append(samples, took)
					} else if failed++; first == nil {
						first = err
					}
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		return samples, failed, first
	})
}

// measure runs one phase between two readings of the server's counters.
func (b *bench) measure(name string, bytes int, fn func() ([]time.Duration, int, error)) {
	t := b.tally(name)
	t.bytes = bytes
	t.around(fn)
	t.done()
}

// tally collects a scenario whose operations are apart from each other, such
// as a pause that needs a resume before the next one.
type tally struct {
	b       *bench
	name    string
	bytes   int
	samples []time.Duration
	failed  int
	first   error
	wall    time.Duration
	used    delta
	prof    func()
}

func (b *bench) tally(name string) *tally {
	t := &tally{b: b, name: b.prefix + name}
	if b.opts.profile != "" && b.srv != nil && b.wanted(name) {
		// One CPU profile at a time: tallies that take turns share the
		// profile of the first.
		t.prof = profiler{b.opts.profile, b.srv}.start(strings.ReplaceAll(t.name, "/", "-"))
	}
	return t
}

func (t *tally) around(fn func() ([]time.Duration, int, error)) {
	before := t.b.reading()
	begin := time.Now()
	samples, failed, err := fn()
	t.wall += time.Since(begin)
	t.used.add(before, t.b.reading())
	t.samples = append(t.samples, samples...)
	t.failed += failed
	if t.first == nil {
		t.first = err
	}
}

// one measures a single operation and returns its error.
func (t *tally) one(fn func() error) error {
	var err error
	t.around(func() ([]time.Duration, int, error) {
		start := time.Now()
		if err = fn(); err != nil {
			return nil, 1, err
		}
		return []time.Duration{time.Since(start)}, 0, nil
	})
	return err
}

func (t *tally) done() {
	if t.prof != nil {
		t.prof()
	}
	m := map[string]float64{}
	if n := len(t.samples); n > 0 {
		slices.Sort(t.samples)
		for name, p := range map[string]float64{"p50_ms": .5, "p95_ms": .95, "p99_ms": .99} {
			m[name] = float64(percentile(t.samples, p)) / 1e6
		}
		m["ops_s"] = float64(n) / t.wall.Seconds()
		if t.bytes > 0 {
			m["mb_s"] = float64(t.bytes) * float64(n) / 1e6 / t.wall.Seconds()
		}
		t.used.perOp(m, float64(n))
	}
	t.b.record(t.name, len(t.samples), t.failed, t.first, m)
}

func (b *bench) wanted(name string) bool { return b.opts.only.MatchString(b.prefix + name) }

func (b *bench) record(name string, ops, failed int, first error, m map[string]float64) {
	if !b.opts.only.MatchString(name) {
		return
	}
	i := slices.IndexFunc(b.rep.Results, func(r *result) bool { return r.Name == name })
	if i < 0 {
		i = len(b.rep.Results)
		b.rep.Results = append(b.rep.Results, &result{Name: name})
	}
	r := b.rep.Results[i]
	r.Ops += ops
	r.Errors += failed
	if r.FirstErr == "" && first != nil {
		r.FirstErr = first.Error()
	}
	m["load"] = loadAvg()
	r.Rounds = append(r.Rounds, m)
}

// reading is the state of all counters at one moment.
type reading struct {
	counters
	ok       bool
	group    int64 // CPU of the container without this process
	groupOK  bool
	device   int64
	deviceOK bool
}

func (b *bench) reading() (s reading) {
	if b.srv == nil {
		return s
	}
	var err error
	if s.counters, err = b.srv.usage(false); err != nil {
		fmt.Fprintln(os.Stderr, "counters:", err)
		return s
	}
	s.ok = true
	s.device, s.deviceOK = groupWritten(b.srv.dataDir)
	if s.group, s.groupOK = groupCPU(); s.groupOK {
		own, err := cpuMicros()
		s.group, s.groupOK = s.group-own, err == nil
	}
	return s
}

// delta adds up what happened between pairs of readings.
type delta struct {
	sum    map[string]float64
	spoilt map[string]bool
	rss    float64
}

func (d *delta) add(before, after reading) {
	if d.sum == nil {
		d.sum, d.spoilt = map[string]float64{}, map[string]bool{}
	}
	put := func(name string, ok bool, from, to int64, unit float64) {
		// A sandbox process that ends takes its count along, so that a
		// counter can also go back: then it says nothing.
		if !ok || to < from {
			d.spoilt[name] = true
			return
		}
		d.sum[name] += float64(to-from) / unit
	}
	ok := before.ok && after.ok
	put("cpu_us_op", ok, before.CPUMicros, after.CPUMicros, 1)
	put("allocs_op", ok, before.Mallocs, after.Mallocs, 1)
	put("alloc_kb_op", ok, before.AllocB, after.AllocB, 1024)
	put("disk_kb_op", ok && before.DiskWritten >= 0, before.DiskWritten, after.DiskWritten, 1024)
	put("group_cpu_us_op", before.groupOK && after.groupOK, before.group, after.group, 1)
	put("device_kb_op", before.deviceOK && after.deviceOK, before.device, after.device, 1024)
	d.rss = max(d.rss, float64(after.RSS)/1024)
}

func (d *delta) perOp(m map[string]float64, ops float64) {
	for name, v := range d.sum {
		if !d.spoilt[name] {
			m[name] = v / ops
		}
	}
	if d.rss > 0 {
		m["rss_kb"] = d.rss
	}
}

// machine measures the machine without safepit: two reports whose machine/ lines
// differ were not taken under the same conditions.
func (b *bench) machine(ctx context.Context) error {
	b.prefix, b.srv = "machine/", nil
	buf := make([]byte, 1<<20)
	b.phase(ctx, "sha256-1MiB", load{bytes: len(buf)}, func(context.Context, int) error {
		hashSink = hashOf(buf)
		return nil
	})
	b.phase(ctx, "fork-exec", load{}, func(ctx context.Context, _ int) error {
		return exec.CommandContext(ctx, "true").Run()
	})
	f, err := os.CreateTemp(b.opts.base, "f")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	b.phase(ctx, "fsync-4KiB", load{}, func(context.Context, int) error {
		if _, err := f.WriteAt(buf[:4096], 0); err != nil {
			return err
		}
		// Not f.Sync, which on macOS asks for F_FULLFSYNC; SQLite does not.
		return syscall.Fsync(int(f.Fd()))
	})
	return nil
}

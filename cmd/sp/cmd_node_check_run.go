package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/doctor"
	"github.com/Danutu89/safepit/internal/entrycheck"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// entryTest is one run of sp node check.
type entryTest struct {
	flags             *joinFlags
	url, level        string
	limits            entryLimits
	sandboxes, atOnce int
	out               io.Writer

	res entrycheck.Result
}

// entryAllowsLocal is for tests: the runtime local never passes.
var entryAllowsLocal = false

// entrySleepWait is how long the sandboxes of a batch may take to fall asleep.
const entrySleepWait = 5 * time.Minute

func (t *entryTest) note(name, status, format string, args ...any) {
	c := entrycheck.Check{Name: name, Status: status, Detail: fmt.Sprintf(format, args...)}
	t.res.Checks = append(t.res.Checks, c)
	fmt.Fprintf(t.out, "%-5s %-10s %s\n", c.Status, c.Name, sanitizeCell(c.Detail))
}

// limit notes something that is measured: with the short test, one that is not
// good enough is only told.
func (t *entryTest) limit(name string, good bool, format string, args ...any) {
	status := entrycheck.OK
	if !good {
		status = entrycheck.Fail
		if t.level == entrycheck.Short {
			status = entrycheck.Warn
		}
	}
	t.note(name, status, format, args...)
}

func (t *entryTest) run(ctx context.Context) entrycheck.Result {
	if !*t.flags.verbose {
		// The runtimes log there.
		was, out, flags := slog.Default(), log.Writer(), log.Flags()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer func() {
			slog.SetDefault(was)
			log.SetOutput(out)
			log.SetFlags(flags)
		}()
	}
	t.res = entrycheck.Result{Level: t.level, Machine: entrycheck.Machine()}
	usable := t.machine()
	t.disk(ctx)
	t.gateway(ctx)
	store, drop := t.store(ctx)
	if usable {
		t.lifecycle(ctx, store)
	} else {
		t.note("sandboxes", entrycheck.Fail, "not tried: no sandbox can run here")
	}
	drop()
	t.res.At = time.Now().UTC()
	t.res.Passed = !slices.ContainsFunc(t.res.Checks, func(c entrycheck.Check) bool { return c.Status == entrycheck.Fail })
	return t.res
}

// machine checks what the runtime needs, and that it is one that isolates.
func (t *entryTest) machine() (usable bool) {
	rep := doctor.Run(doctor.NewProbe(), doctor.Options{DataDir: *t.flags.dataDir, Runtime: *t.flags.runtime, NoJailer: *t.flags.noJailer})
	t.res.Runtime = rep.Selected
	if rep.Selected == "local" && entryAllowsLocal {
		t.note("runtime", entrycheck.OK, "local, for a test")
		return true
	}
	usable = rep.Production && rep.Usable
	for _, c := range rep.Checks {
		if c.Status == doctor.StatusFail {
			usable = false
			t.note(c.Name, entrycheck.Fail, "%s. %s", c.Detail, c.Fix)
		}
	}
	switch {
	case rep.Selected == "local":
		t.note("runtime", entrycheck.Fail, "local runs sandboxes without any isolation, and is for development only")
		return false
	case rep.Selected == doctor.SelectedNone:
		t.note("runtime", entrycheck.Fail, "neither Firecracker nor gVisor works here")
		return false
	case rep.Selected == "gvisor" && t.level == entrycheck.Full:
		t.note("runtime", entrycheck.Fail, "gVisor, without a virtual machine around each sandbox: a node for everybody's sandboxes needs /dev/kvm and Firecracker")
	case rep.Selected == "gvisor":
		t.note("runtime", entrycheck.Warn, "gVisor: this machine has no usable /dev/kvm, or was told not to use it, so sandboxes are isolated by a kernel in user space and not by a virtual machine")
	case *t.flags.noJailer:
		t.limit("runtime", false, "Firecracker without its jailer: who breaks out of a sandbox is root here")
	default:
		t.note("runtime", entrycheck.OK, "Firecracker with its jailer, /dev/kvm works")
	}
	return usable
}

// disk checks that files are cloned, and how fast the disk is.
func (t *entryTest) disk(ctx context.Context) {
	dir := *t.flags.dataDir
	clones, err := runtime.CanClone(dir)
	switch {
	case err != nil:
		t.note("disk", entrycheck.Fail, "cannot write in %s: %v", dir, err)
		return
	case clones:
		t.note("reflink", entrycheck.OK, "%s clones files: a sandbox's copy of its template costs nothing", dir)
	case t.res.Runtime != "firecracker":
		t.note("reflink", entrycheck.OK, "%s does not clone files, and %s does not need that", dir, t.res.Runtime)
	default:
		t.limit("reflink", false, "%s does not clone files: put it on XFS or btrfs, or each sandbox starts from a full copy of its template", dir)
	}
	size := diskBytes
	if t.level == entrycheck.Short {
		size /= 4
	}
	write, read, err := diskSpeed(ctx, dir, size)
	if err != nil {
		t.note("disk", entrycheck.Fail, "%v", err)
		return
	}
	t.limit("disk", min(write, read) >= float64(t.limits.disk), "writes %.0f MB/s and reads %.0f MB/s, at least %d are needed", write, read, t.limits.disk)
}

// diskBytes is how much the full test writes. Tests write less.
var diskBytes = int64(1 << 30)

// diskSpeed writes a file of size bytes in dir and reads it again, in MB/s.
func diskSpeed(ctx context.Context, dir string, size int64) (write, read float64, err error) {
	f, err := os.CreateTemp(dir, ".speed-*")
	if err != nil {
		return 0, 0, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	buf := make([]byte, 4<<20)
	rand.Read(buf)
	speed := func(since time.Time) float64 { return float64(size) / 1e6 / time.Since(since).Seconds() }
	start := time.Now()
	for n := int64(0); n < size; n += int64(len(buf)) {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		if _, err := f.Write(buf); err != nil {
			return 0, 0, err
		}
	}
	if err := f.Sync(); err != nil {
		return 0, 0, err
	}
	write = speed(start)
	dropFromCache(f)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, 0, err
	}
	start = time.Now()
	for {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		if _, err := f.Read(buf); err == io.EOF {
			return write, speed(start), nil
		} else if err != nil {
			return 0, 0, err
		}
	}
}

// gateway checks that the gateway answers, and how far away it is.
func (t *entryTest) gateway(ctx context.Context) {
	if t.url == "" {
		t.limit("gateway", false, "not known: name its URL, or set SAFEPIT_GATEWAY_URL")
		return
	}
	hc := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(t.url, "/")+"/healthz", nil)
	if err == nil {
		var resp *http.Response
		if resp, err = hc.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				err = fmt.Errorf("it answers %s", resp.Status)
			}
		}
	}
	if err != nil {
		t.note("gateway", entrycheck.Fail, "%s can't be reached: %v", t.url, err)
		return
	}
	t.distance(ctx, "gateway", t.url)
}

// distance notes how long a connection to the host of rawURL takes: one round
// trip, without the time that the server there needs.
func (t *entryTest) distance(ctx context.Context, name, rawURL string) {
	d, err := connectTime(ctx, rawURL)
	if err != nil {
		t.note(name, entrycheck.Fail, "%s can't be reached: %v", rawURL, err)
		return
	}
	t.limit(name, d <= t.limits.distance, "%s is %.1f ms away, at most %v is good", rawURL, float64(d.Microseconds())/1000, t.limits.distance)
}

// connectTime is the median time of ten connections to the host of rawURL.
func connectTime(ctx context.Context, rawURL string) (time.Duration, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, err
	}
	port := cmp.Or(u.Port(), map[string]string{"http": "80"}[u.Scheme], "443")
	d := net.Dialer{Timeout: 10 * time.Second}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return 0, err
	}
	addr := c.RemoteAddr().String() // so that no name is looked up in what counts
	c.Close()
	took := make([]time.Duration, 10)
	for i := range took {
		start := time.Now()
		if c, err = d.DialContext(ctx, "tcp", addr); err != nil {
			return 0, err
		}
		took[i] = time.Since(start)
		c.Close()
	}
	return median(took), nil
}

func median(d []time.Duration) time.Duration {
	if len(d) == 0 {
		return 0
	}
	d = slices.Sorted(slices.Values(d))
	return d[len(d)/2]
}

// store checks the snapshot store, and how fast the port of the machine is by
// it. It returns the spec of a place of the test in it, which drop deletes. ""
// is the disk.
func (t *entryTest) store(ctx context.Context) (spec string, drop func()) {
	drop = func() {}
	if !strings.HasPrefix(*t.flags.snapshots, "s3://") {
		// What sleeps on a node of an owner stays there.
		if t.level == entrycheck.Full {
			t.note("s3", entrycheck.Fail, "no S3 store in --snapshots: what sleeps here would be lost with the machine, and wakes nowhere else")
		}
		return "", drop
	}
	u, err := url.Parse(*t.flags.snapshots)
	if err != nil {
		t.note("s3", entrycheck.Fail, "--snapshots is not a URL")
		return "", drop
	}
	id := make([]byte, 8)
	rand.Read(id)
	u.Path = "/" + strings.TrimLeft(strings.TrimRight(u.Path, "/")+"/node-check/"+hex.EncodeToString(id), "/")
	st, err := snapshot.Open(u.String(), "")
	if err != nil {
		t.note("s3", entrycheck.Fail, "%v", err)
		return "", drop
	}
	drop = func() {
		// Also after Ctrl-C: nothing else would ever look there.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if err := emptyStore(ctx, st); err != nil {
			t.note("s3", entrycheck.Fail, "cannot delete what the test wrote under node-check/ in the bucket: %v", err)
		}
	}
	t.distance(ctx, "s3", s3Endpoint(u))
	up, down, err := portSpeed(ctx, st)
	if err != nil {
		t.note("port", entrycheck.Fail, "cannot write to the snapshot store and read it again: %v", err)
		return u.String(), drop
	}
	t.res.PortMbps = int(up)
	t.limit("port", min(up, down) >= float64(t.limits.port), "sends %.0f Mbit/s to the snapshot store and gets %.0f, at least %d are needed", up, down, t.limits.port)
	return u.String(), drop
}

// s3Endpoint is where the store of u is, by the rules of snapshot.NewS3.
func s3Endpoint(u *url.URL) string {
	q := u.Query()
	if ep := q.Get("endpoint"); ep != "" {
		return ep
	}
	if r := q.Get("region"); r != "" && r != "us-east-1" {
		return "https://s3." + r + ".amazonaws.com"
	}
	return "https://s3.amazonaws.com"
}

func emptyStore(ctx context.Context, st snapshot.SnapshotStore) error {
	list, err := st.List(ctx, "")
	if err != nil {
		return err
	}
	return errors.Join(each(len(list), 16, func(i int) error { return st.Delete(ctx, list[i].Key) })...)
}

// The port is measured with a few connections at once, as one seldom fills it.
const (
	portStreams = 8
	portObject  = 16 << 20
)

// portTime is how long the port is measured, each way. Tests make it shorter.
var portTime = 8 * time.Second

// portSpeed is how fast this machine sends to st and gets from it, in Mbit/s.
func portSpeed(ctx context.Context, st snapshot.SnapshotStore) (up, down float64, err error) {
	buf := make([]byte, portObject)
	rand.Read(buf)
	key := func(i int) string { return fmt.Sprintf("port/%d", i) }
	measure := func(one func(i int) (int64, error)) (float64, error) {
		var bytes atomic.Int64
		start := time.Now()
		errs := each(portStreams, portStreams, func(i int) error {
			for first := true; first || time.Since(start) < portTime; first = false {
				n, err := one(i)
				if err != nil {
					return err
				}
				bytes.Add(n)
			}
			return nil
		})
		return float64(bytes.Load()) * 8 / 1e6 / time.Since(start).Seconds(), errors.Join(errs...)
	}
	if up, err = measure(func(i int) (int64, error) { return st.Put(ctx, key(i), bytes.NewReader(buf)) }); err != nil {
		return 0, 0, err
	}
	down, err = measure(func(i int) (int64, error) {
		r, err := st.Get(ctx, key(i))
		if err != nil {
			return 0, err
		}
		defer r.Close()
		n, err := io.Copy(io.Discard, r)
		if err == nil && n != portObject {
			err = fmt.Errorf("read %d bytes of %d", n, portObject)
		}
		return n, err
	})
	return up, down, err
}

// each calls fn for 0 to n-1, atOnce at a time, and returns the errors by number.
func each(n, atOnce int, fn func(i int) error) []error {
	errs := make([]error, n)
	places := make(chan struct{}, atOnce)
	var wg sync.WaitGroup
	for i := range n {
		places <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-places }()
			errs[i] = fn(i)
		}()
	}
	wg.Wait()
	return errs
}

// lifecycle runs sandboxes on a server of the test's own: as many together as the
// machine has room for, until all had their turn.
func (t *entryTest) lifecycle(ctx context.Context, store string) {
	dir := filepath.Join(*t.flags.dataDir, "check")
	fail := func(err error) { t.note("sandboxes", entrycheck.Fail, "%v", err) }
	if err := removeCheckDir(dir, t.res.Runtime); err != nil {
		fail(err)
		return
	}
	defer func() {
		if err := removeCheckDir(dir, t.res.Runtime); err != nil {
			t.note("cleanup", entrycheck.Fail, "%v", err)
		}
	}()
	if err := makeCheckDir(dir, *t.flags.dataDir); err != nil {
		fail(err)
		return
	}
	lg := logger(true)
	if !*t.flags.verbose {
		lg = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	c := t.flags
	a, err := app.Start(ctx, app.Config{
		Role: "all", Listen: "127.0.0.1:0", Store: "memory", DataDir: dir, NodeID: "check", NoHandover: true,
		HibernateAfter: time.Second, TickInterval: 250 * time.Millisecond,
		Runtime: t.res.Runtime, NoJailer: *c.noJailer, NoTemplateSnapshots: *c.noSnapshots, NoFreePageReporting: *c.noReporting,
		OneCPUPerVM: *c.oneCPU, BootTimeout: *c.bootTimeout, RestoreConcurrency: *c.restores,
		ReadyVMs: *c.readyVMs, ReadyVMsMemory: *c.readyMemory, SharedCPU: c.sharedCPU, Resources: c.resources,
		Snapshots: store, Logger: lg,
	})
	if err != nil {
		fail(fmt.Errorf("the runtime does not start: %w", err))
		return
	}
	defer a.Close()
	nodes, err := a.Gateway.Nodes(ctx)
	if err != nil || len(nodes) != 1 {
		fail(fmt.Errorf("the node of the test did not register: %v", err))
		return
	}
	t.cpu(nodes[0])
	batch := min(t.sandboxes, fitting(nodes[0].Free))
	if batch < 1 {
		fail(errors.New("this machine has no room for a single sandbox beside what the node keeps for itself (--keep-memory, --keep-cpus)"))
		return
	}
	cl, err := client.New(client.Config{BaseURL: a.URL, APIKey: a.APIKey, HTTPClient: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: t.atOnce}}})
	if err != nil {
		fail(err)
		return
	}
	r := &entrySandboxes{cl: cl, atOnce: t.atOnce, processes: t.res.Runtime != "local"}
	for left := t.sandboxes; left > 0 && ctx.Err() == nil; left -= batch {
		r.batch(ctx, min(batch, left))
		if len(r.lost) > 0 {
			break // it won't get better
		}
	}
	if left, err := cl.ListSandboxes(ctx); err != nil {
		r.lost = append(r.lost, err)
	} else if len(left) > 0 && len(r.lost) == 0 {
		r.lost = append(r.lost, fmt.Errorf("%d are still there after they were deleted", len(left)))
	}
	if len(r.lost) > 0 {
		t.note("sandboxes", entrycheck.Fail, "%d of %d were good to the end. The first that was not: %v", r.good, t.sandboxes, r.lost[0])
		return
	}
	ms := func(d []time.Duration) string { return median(d).Round(time.Millisecond).String() }
	t.note("sandboxes", entrycheck.OK, "%d made, used, put to sleep, woken and deleted, up to %d together, none lost (median: made in %s, woken in %s)",
		r.good, batch, ms(r.created), ms(r.woken))
}

// cpu notes the group of the machine: snapshots with memory wake only on a node
// of the same one.
func (t *entryTest) cpu(n proto.AdminNode) {
	t.res.CPU = n.CPUTemplate
	group := cmp.Or(n.CPUTemplate, "none with this runtime")
	if want := t.limits.cpuGroup; want != "" {
		t.limit("cpu", n.CPUTemplate == want, "%d CPUs, group %s; the other nodes have %s", goruntime.NumCPU(), group, want)
		return
	}
	t.note("cpu", entrycheck.OK, "%d CPUs, group %s: sandboxes move and wake only between nodes of one group", goruntime.NumCPU(), group)
}

// fitting is how many sandboxes of the default size have room in free.
func fitting(free *proto.NodeFree) int {
	fit := int64(1 << 20)
	if free != nil && free.MemoryMiB != nil {
		fit = min(fit, *free.MemoryMiB/proto.DefaultMemoryMiB)
	}
	if free != nil && free.VCPUs != nil {
		fit = min(fit, *free.VCPUs/proto.DefaultVCPUs)
	}
	return int(fit)
}

// makeCheckDir makes the data directory of the test's server beside that of the
// node, on the same disk, with the kernel and the templates of the node.
func makeCheckDir(dir, dataDir string) error {
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	return errors.Join(
		os.Symlink(runtime.DefaultKernelPath(dataDir), runtime.DefaultKernelPath(dir)),
		os.Symlink(runtime.DefaultTemplatesDir(dataDir), runtime.DefaultTemplatesDir(dir)))
}

// removeCheckDir removes what a test left, with the sandboxes that still run if
// it was killed.
func removeCheckDir(dir, name string) error {
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	// Opening the runtime there ends what runs, unless another test holds it.
	rt, err := runtime.Open(name, dir, runtime.Options{NoTemplateSnapshots: true})
	if err != nil {
		return fmt.Errorf("cannot end what the test left in %s: %w", dir, err)
	}
	if err := errors.Join(rt.Close(), os.RemoveAll(dir)); err != nil {
		return fmt.Errorf("cannot remove %s: %w", dir, err)
	}
	return nil
}

// entrySandboxes takes sandboxes through their life.
type entrySandboxes struct {
	cl        *client.Client
	atOnce    int
	processes bool // of the guest live through its sleep
	good      int
	lost      []error

	mu             sync.Mutex
	created, woken []time.Duration
}

type entrySandbox struct {
	id, sum, pid string
	err          error
}

// batch takes n sandboxes through all steps, each step with all of them before
// the next: n are there at once.
func (r *entrySandboxes) batch(ctx context.Context, n int) {
	all := make([]entrySandbox, n)
	step := func(what string, fn func(sb *entrySandbox) error) {
		each(n, r.atOnce, func(i int) error {
			sb := &all[i]
			if sb.err == nil {
				if err := fn(sb); err != nil {
					sb.err = fmt.Errorf("%s %s: %w", cmp.Or(sb.id, "one"), what, err)
				}
			}
			return nil
		})
	}
	timed := func(into *[]time.Duration, fn func() error) error {
		start := time.Now()
		err := fn()
		r.mu.Lock()
		defer r.mu.Unlock()
		*into = append(*into, time.Since(start))
		return err
	}
	step("was not made", func(sb *entrySandbox) error {
		return timed(&r.created, func() error {
			got, err := r.cl.CreateSandbox(ctx, proto.CreateSandboxRequest{})
			sb.id = got.ID
			return err
		})
	})
	step("could not be used", func(sb *entrySandbox) error {
		out, err := r.sh(ctx, sb.id, "head -c 8388608 /dev/urandom > entry-check && cksum < entry-check")
		if sb.sum = out; err != nil || !r.processes {
			return err
		}
		sb.pid, err = r.sh(ctx, sb.id, "sleep 100000 > /dev/null 2>&1 & echo $!")
		return err
	})
	step("could not be paused", func(sb *entrySandbox) error {
		_, err := r.cl.Pause(ctx, sb.id)
		return err
	})
	step("did not fall asleep", func(sb *entrySandbox) error { return r.asleep(ctx, sb.id) })
	step("did not wake", func(sb *entrySandbox) error {
		return timed(&r.woken, func() error {
			_, err := r.cl.Resume(ctx, sb.id)
			return err
		})
	})
	step("is not what it was before its sleep", func(sb *entrySandbox) error {
		out, err := r.sh(ctx, sb.id, "cksum < entry-check")
		if err == nil && out != sb.sum {
			err = fmt.Errorf("its file changed: %q, not %q", out, sb.sum)
		}
		if err == nil && r.processes {
			_, err = r.sh(ctx, sb.id, "kill -0 "+sb.pid)
		}
		return err
	})
	// Also those that something went wrong with.
	each(n, r.atOnce, func(i int) error {
		sb := &all[i]
		if sb.id == "" {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := r.cl.DeleteSandbox(ctx, sb.id); err != nil && sb.err == nil {
			sb.err = fmt.Errorf("%s was not deleted: %w", sb.id, err)
		}
		return nil
	})
	for _, sb := range all {
		if sb.err != nil {
			r.lost = append(r.lost, sb.err)
		} else {
			r.good++
		}
	}
}

func (r *entrySandboxes) sh(ctx context.Context, id, script string) (string, error) {
	res, err := r.cl.Exec(ctx, id, proto.ExecRequest{Shell: script, TimeoutMs: 60_000})
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("a command ended with %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return strings.TrimSpace(res.Stdout), err
}

// asleep returns once the memory of a paused sandbox is in the snapshot store.
func (r *entrySandboxes) asleep(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, entrySleepWait)
	defer cancel()
	for {
		sb, err := r.cl.GetSandbox(ctx, id)
		switch {
		case err != nil:
			return err
		case sb.State == proto.StateHibernated:
			return nil
		case sb.State != proto.StatePaused:
			return fmt.Errorf("it is %s %s", sb.State, sb.StateReason)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("it is still paused: %w", ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

var hashSink [32]byte

func hashOf(b []byte) [32]byte { return sha256.Sum256(b) }

func onlyLocal(o *options) bool { return o.runtime != "local" }

// onPostgres leaves out of a Postgres run what the store has no part in.
func onPostgres(o *options) bool { return o.postgres != "" }

// onlyNamed leaves a group out unless it is asked for.
func onlyNamed(*options) bool { return true }

func allGroups() []group {
	return []group{
		{name: "life", run: lifecycle},
		{name: "warm", run: warmCreates, optional: onPostgres},
		{name: "ready-off", run: readyCreates, optional: onlyNamed},
		{name: "ready", run: readyCreates, optional: onlyNamed, setup: func(_ *bench, c *serveConfig) error {
			// Half for each size.
			c.ReadyVMs, c.ReadyMemory = 2*warmBurst, 8192
			return nil
		}},
		{name: "exec", run: execs},
		{name: "files", run: files, optional: onPostgres},
		{name: "hibernate", run: hibernation, optional: onPostgres, setup: func(_ *bench, c *serveConfig) error {
			// Right after the pause: what is left is the work.
			c.Hibernate, c.Tick = time.Millisecond, 5*time.Millisecond
			return nil
		}},
		{name: "fork", run: forks, optional: onPostgres},
		{name: "preview", run: previews, optional: onPostgres},
		{name: "egress", run: egress, optional: onPostgres, setup: egressSetup},
		// The gateway and its store do the same on every runtime.
		{name: "control", run: control, optional: onlyLocal},
		{name: "tunnel", run: topology, split: "tunnel", optional: func(o *options) bool { return onlyLocal(o) || onPostgres(o) }},
		{name: "direct", run: topology, split: "direct", optional: func(o *options) bool { return onlyLocal(o) || onPostgres(o) }},
	}
}

func groupNames() []string {
	var names []string
	for _, g := range allGroups() {
		names = append(names, g.name)
	}
	return names
}

func (b *bench) create(ctx context.Context, egress *proto.EgressPolicy) (string, error) {
	return b.createSized(ctx, b.opts.memory, egress)
}

func (b *bench) createSized(ctx context.Context, memory int, egress *proto.EgressPolicy) (string, error) {
	sb, err := b.c.CreateSandbox(ctx, proto.CreateSandboxRequest{MemoryMiB: memory, Egress: egress})
	return sb.ID, err
}

func (b *bench) exec(ctx context.Context, id string, req proto.ExecRequest) (proto.ExecResult, error) {
	res, err := b.c.Exec(ctx, id, req)
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("exit code %d: %s%s", res.ExitCode, res.Error, res.Stderr)
	}
	return res, err
}

func (b *bench) execTrue(ctx context.Context, id string) error {
	_, err := b.exec(ctx, id, proto.ExecRequest{Cmd: []string{"true"}})
	return err
}

// post calls what the client has no method for.
func (b *bench) post(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.srv.URL+path, strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+b.srv.Key)
	req.Header.Set("Content-Type", "application/json")
	body, err := do(b.hc, req)
	if err == nil && out != nil {
		err = json.Unmarshal(body, out)
	}
	return err
}

func do(hc *http.Client, req *http.Request) ([]byte, error) {
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode/100 != 2 {
		err = fmt.Errorf("%s: %.200s", resp.Status, body)
	}
	return body, err
}

// parallel calls fn n times at once.
func parallel(n int, fn func(i int) error) error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = fn(i)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// lifecycle: the way of a sandbox from create to destroy.
func lifecycle(ctx context.Context, b *bench) error {
	n := b.opts.batch
	// The first one makes the pools, the connections and the template's
	// caches; it is what a server's first user sees, not the next ones.
	b.phase(ctx, "create-exec-first", load{fixed: 1}, func(ctx context.Context, _ int) error {
		id, err := b.create(ctx, nil)
		return errors.Join(err, b.execTrue(ctx, id), b.c.DeleteSandbox(ctx, id))
	})

	ids := make([]string, n)
	empty, err := b.srv.usage(true)
	if err != nil {
		return err
	}
	b.phase(ctx, "create", load{fixed: n}, func(ctx context.Context, i int) (err error) {
		ids[i], err = b.create(ctx, nil)
		return err
	})
	if slices.Contains(ids, "") {
		return errors.New("a sandbox could not be created")
	}
	b.phase(ctx, "first-exec", load{fixed: n}, func(ctx context.Context, i int) error { return b.execTrue(ctx, ids[i]) })
	full, err := b.srv.usage(true)
	if err != nil {
		return err
	}
	// Go keeps freed pages for a while, so that its heap in use says more
	// about a sandbox than the resident memory of the server.
	mem := float64(full.SandboxRSS-empty.SandboxRSS+full.HeapInuse-empty.HeapInuse) / 1024 / float64(n)
	b.record(b.prefix+"idle-sandbox", n, 0, nil, map[string]float64{"mem_kb": mem, "rss_kb": float64(full.RSS) / 1024})

	b.phase(ctx, "pause", load{fixed: n}, func(ctx context.Context, i int) error {
		return b.post(ctx, "/v1/sandboxes/"+ids[i]+"/pause", nil)
	})
	b.phase(ctx, "resume", load{fixed: n}, func(ctx context.Context, i int) error {
		return b.post(ctx, "/v1/sandboxes/"+ids[i]+"/resume", nil)
	})
	b.phase(ctx, "destroy", load{fixed: n}, func(ctx context.Context, i int) error { return b.c.DeleteSandbox(ctx, ids[i]) })

	b.phase(ctx, "create-exec", load{fixed: n}, func(ctx context.Context, i int) (err error) {
		if ids[i], err = b.create(ctx, nil); err != nil {
			return err
		}
		return b.execTrue(ctx, ids[i])
	})
	if err := parallel(n, func(i int) error { return b.c.DeleteSandbox(ctx, ids[i]) }); err != nil {
		return err
	}
	b.phase(ctx, fmt.Sprintf("create-exec-c%d", n), load{fixed: n, callers: n}, func(ctx context.Context, i int) (err error) {
		if ids[i], err = b.create(ctx, nil); err != nil {
			return err
		}
		return b.execTrue(ctx, ids[i])
	})
	return parallel(n, func(i int) error { return b.c.DeleteSandbox(ctx, ids[i]) })
}

// warmBurst is how many sandboxes are asked for at once in warm/create-c10,
// on every machine: the number is in the name.
const warmBurst = 10

// warmCreates: creates on a server that has run for a while. A group starts on
// an empty data directory, so on Firecracker the creates of "life" boot, or
// share the machine with the build of the template's snapshot. Here they start
// once the snapshot is there, and one that booted anyway is an error.
func warmCreates(ctx context.Context, b *bench) error {
	if err := b.awaitTemplate(ctx, b.opts.memory); err != nil {
		return err
	}
	burst := func(name string, times, callers int) error {
		t := b.tally(name)
		defer t.done()
		for range times {
			ids := make([]string, warmBurst)
			t.around(func() (samples []time.Duration, failed int, first error) {
				took := make([]time.Duration, warmBurst)
				errs := make([]error, warmBurst)
				create := func(i int) {
					start := time.Now()
					ids[i], errs[i] = b.create(ctx, nil)
					took[i] = time.Since(start)
				}
				if callers == 1 {
					for i := range warmBurst {
						create(i)
					}
				} else {
					_ = parallel(warmBurst, func(i int) error { create(i); return nil })
				}
				for i, err := range errs {
					if err == nil {
						samples = append(samples, took[i])
					} else if failed++; first == nil {
						first = err
					}
				}
				return samples, failed, first
			})
			for _, id := range ids {
				if id == "" {
					continue
				}
				restored, err := b.restored(ctx, id)
				if err == nil && !restored {
					err = errors.New("a sandbox booted instead of using the template's snapshot")
				}
				if err != nil {
					t.failed++
					if t.first == nil {
						t.first = err
					}
				}
				if err := b.c.DeleteSandbox(ctx, id); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := burst("create", 1, 1); err != nil {
		return err
	}
	return burst(fmt.Sprintf("create-c%d", warmBurst), 2, warmBurst)
}

// awaitTemplate creates sandboxes until one comes from a template snapshot: the
// first of a size has the node make it, in the background.
func (b *bench) awaitTemplate(ctx context.Context, memory int) error {
	for limit := time.Now().Add(3 * time.Minute); ; {
		id, err := b.createSized(ctx, memory, nil)
		if err != nil {
			return err
		}
		restored, err := b.restored(ctx, id)
		if err := errors.Join(err, b.c.DeleteSandbox(ctx, id)); err != nil || restored {
			return err
		}
		if time.Now().After(limit) {
			return errors.New("no template snapshot after 3 minutes")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// restored reports whether a sandbox started without a boot. Only Firecracker
// boots: elsewhere it is always true.
func (b *bench) restored(ctx context.Context, id string) (bool, error) {
	if b.opts.runtime != "firecracker" {
		return true, nil
	}
	res, err := b.exec(ctx, id, proto.ExecRequest{Cmd: []string{"cat", "/proc/cmdline"}})
	return strings.Contains(res.Stdout, "safepit.template=1"), err
}

// execs: commands in a sandbox that runs.
func execs(ctx context.Context, b *bench) error {
	id, err := b.create(ctx, nil)
	if err != nil {
		return err
	}
	if err := b.execTrue(ctx, id); err != nil {
		return err
	}
	for _, c := range b.opts.conc {
		b.phase(ctx, fmt.Sprintf("true-c%d", c), load{callers: c}, func(ctx context.Context, _ int) error { return b.execTrue(ctx, id) })
	}
	// Until the first byte of output, not until the command ends.
	t := b.tally("stream-first-byte")
	t.around(func() (samples []time.Duration, failed int, first error) {
		begin := time.Now()
		for i := 0; i < 3 || time.Since(begin) < b.opts.budget; i++ {
			start := time.Now()
			var took time.Duration
			_, err := b.c.ExecStream(ctx, id, proto.ExecRequest{Cmd: []string{"echo", "x"}}, func(e proto.ExecEvent) {
				if took == 0 && e.Type == "stdout" {
					took = time.Since(start)
				}
			})
			if err == nil && took == 0 {
				err = errors.New("no output")
			}
			if err != nil {
				failed++
				first = err
				continue
			}
			samples = append(samples, took)
		}
		return samples, failed, first
	})
	t.done()
	const size = 8 << 20
	b.phase(ctx, "stream-8MiB", load{bytes: size}, func(ctx context.Context, _ int) error {
		got := 0
		_, err := b.c.ExecStream(ctx, id, proto.ExecRequest{Shell: fmt.Sprintf("yes 0123456789abcdef | head -c %d", size)}, func(e proto.ExecEvent) {
			if e.Type == "stdout" {
				got += len(e.Data)
			}
		})
		if err == nil && got != size {
			err = fmt.Errorf("%d bytes of %d", got, size)
		}
		return err
	})
	return b.c.DeleteSandbox(ctx, id)
}

func files(ctx context.Context, b *bench) error {
	id, err := b.create(ctx, nil)
	if err != nil {
		return err
	}
	for _, s := range []struct {
		name string
		size int
	}{{"1KiB", 1 << 10}, {"1MiB", 1 << 20}, {"64MiB", 64 << 20}} {
		data := bytes.Repeat([]byte("0123456789abcde\n"), s.size/16)
		b.phase(ctx, "put-"+s.name, load{bytes: s.size}, func(ctx context.Context, _ int) error {
			return b.c.WriteFile(ctx, id, "f-"+s.name, data, 0o644)
		})
		if b.wanted("get-" + s.name) {
			if err := b.c.WriteFile(ctx, id, "f-"+s.name, data, 0o644); err != nil {
				return err
			}
		}
		b.phase(ctx, "get-"+s.name, load{bytes: s.size}, func(ctx context.Context, _ int) error {
			got, err := b.c.ReadFile(ctx, id, "f-"+s.name)
			if err == nil && len(got) != s.size {
				err = fmt.Errorf("%d bytes of %d", len(got), s.size)
			}
			return err
		})
	}
	return b.c.DeleteSandbox(ctx, id)
}

// fill puts incompressible data into the sandbox.
func (b *bench) fill(ctx context.Context, id string) error {
	_, err := b.exec(ctx, id, proto.ExecRequest{Shell: fmt.Sprintf("head -c %d /dev/urandom > data", b.opts.dataMiB<<20), TimeoutMs: 300_000})
	return err
}

// times is how often scenarios that are slow and take turns run.
func (b *bench) times(ctx context.Context, fn func() error) error {
	begin := time.Now()
	for i := 0; i < b.opts.batch && (i < 2 || time.Since(begin) < 4*b.opts.budget); i++ {
		if err := errors.Join(ctx.Err(), fn()); err != nil {
			return err
		}
	}
	return nil
}

// hibernation: a paused sandbox goes to disk, and a resume with an exec after it
// brings it back. An exec alone doesn't wake what a client paused.
func hibernation(ctx context.Context, b *bench) error {
	id, err := b.create(ctx, nil)
	if err != nil {
		return err
	}
	// The polls are in the CPU and the allocations of this scenario, but not in
	// what it writes.
	asleep := func() error {
		if err := b.post(ctx, "/v1/sandboxes/"+id+"/pause", nil); err != nil {
			return err
		}
		// Long: a Firecracker snapshot is the whole disk and memory, minutes of
		// writing on a slow machine.
		limit := time.Now().Add(15 * time.Minute)
		for time.Now().Before(limit) {
			sb, err := b.c.GetSandbox(ctx, id)
			if err != nil {
				return err
			}
			if sb.State == proto.StateHibernated {
				return nil
			}
			time.Sleep(2 * time.Millisecond)
		}
		return errors.New("the sandbox did not hibernate")
	}
	resume := func() error { return b.post(ctx, "/v1/sandboxes/"+id+"/resume", nil) }
	for _, suffix := range []string{"", "-data"} {
		if suffix != "" {
			if err := errors.Join(resume(), b.fill(ctx, id)); err != nil {
				return err
			}
		}
		if err := asleep(); err != nil {
			return err
		}
		wake, sleep := b.tally("wake-exec"+suffix), b.tally("pause-hibernate"+suffix)
		err := b.times(ctx, func() error {
			if err := wake.one(func() error {
				if err := resume(); err != nil {
					return err
				}
				return b.execTrue(ctx, id)
			}); err != nil {
				return err
			}
			return sleep.one(asleep)
		})
		wake.done()
		sleep.done()
		if err != nil {
			return err
		}
	}
	return b.c.DeleteSandbox(ctx, id)
}

func (b *bench) fork(ctx context.Context, id string) (string, error) {
	var sb proto.Sandbox
	err := b.post(ctx, "/v1/sandboxes/"+id+"/fork", &sb)
	return sb.ID, err
}

func forks(ctx context.Context, b *bench) error {
	id, err := b.create(ctx, nil)
	if err != nil {
		return err
	}
	n := b.opts.forks
	for _, suffix := range []string{"", "-data"} {
		if suffix != "" {
			if err := b.fill(ctx, id); err != nil {
				return err
			}
		}
		t := b.tally("fork" + suffix)
		err := b.times(ctx, func() error {
			var child string
			if err := t.one(func() (err error) { child, err = b.fork(ctx, id); return err }); err != nil {
				return err
			}
			return b.c.DeleteSandbox(ctx, child)
		})
		t.done()
		if err != nil {
			return err
		}
		// One operation is all n of them.
		t = b.tally(fmt.Sprintf("fork%s-x%d", suffix, n))
		for range 2 {
			children := make([]string, n)
			err := t.one(func() error {
				return parallel(n, func(i int) (err error) { children[i], err = b.fork(ctx, id); return err })
			})
			for _, child := range children {
				if child != "" {
					err = errors.Join(err, b.c.DeleteSandbox(ctx, child))
				}
			}
			if err != nil {
				t.done()
				return err
			}
		}
		t.done()
	}
	return b.c.DeleteSandbox(ctx, id)
}

// helper returns the path of this program inside the sandbox: the base
// template has neither a web server nor a client that fits.
func (b *bench) helper(ctx context.Context, id string) (string, error) {
	exe, err := os.Executable()
	if err != nil || b.opts.runtime == "local" {
		return exe, err
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		return "", err
	}
	return "/tmp/safepit-bench", b.c.WriteFile(ctx, id, "/tmp/safepit-bench", data, 0o755)
}

func previews(ctx context.Context, b *bench) error {
	id, err := b.create(ctx, nil)
	if err != nil {
		return err
	}
	helper, err := b.helper(ctx, id)
	if err != nil {
		return err
	}
	addr, err := freeAddr() // the local runtime shares the machine's ports
	if err != nil {
		return err
	}
	if _, err := b.exec(ctx, id, proto.ExecRequest{Cmd: []string{helper, "guest", "-listen", addr}, Background: true}); err != nil {
		return err
	}
	port := addr[strings.LastIndex(addr, ":")+1:]
	host := port + "-" + id + ".safepit.localhost"
	get := func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.srv.URL+"/", nil)
		if err != nil {
			return err
		}
		req.Host = host
		body, err := do(b.hc, req)
		if err == nil && string(body) != "ok\n" {
			err = fmt.Errorf("unexpected body %.100q", body)
		}
		return err
	}
	for limit := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		err := get(ctx)
		if err == nil {
			break
		}
		if time.Now().After(limit) {
			return err
		}
	}
	for _, c := range b.opts.conc {
		b.phase(ctx, fmt.Sprintf("get-c%d", c), load{callers: c}, func(ctx context.Context, _ int) error { return get(ctx) })
	}
	return b.c.DeleteSandbox(ctx, id)
}

const egressBody = 64 << 20

// egressSetup starts the server beyond the proxy, once per run.
func egressSetup(b *bench, c *serveConfig) error {
	if err := startTarget(b.opts.base); err != nil {
		return err
	}
	c.EgressHost, c.RootCA = true, target.caFile
	return nil
}

func egress(ctx context.Context, b *bench) error {
	open := false
	plain := &proto.EgressPolicy{AllowDomains: []string{"localhost"}, BlockPrivate: &open}
	intercept := *plain
	intercept.Credentials = []proto.Credential{{Domain: "localhost", Header: "X-Bench", Value: "bench-credential"}}
	kinds := []struct {
		name   string
		policy *proto.EgressPolicy
		flag   string
	}{{"connect", plain, ""}, {"intercept", &intercept, ""}}
	if b.opts.runtime == "local" {
		// The same requests around the proxy; an isolated guest has no other way out.
		kinds = append(kinds, struct {
			name   string
			policy *proto.EgressPolicy
			flag   string
		}{"none", plain, "-direct"})
	}
	for _, k := range kinds {
		id, err := b.create(ctx, k.policy)
		if err != nil {
			return err
		}
		helper, err := b.helper(ctx, id)
		if err != nil {
			return err
		}
		for _, s := range []struct {
			name, path string
			bytes, n   int
			fresh      bool
		}{{"new-conn", "/small", 0, 1 << 20, true}, {"reused-conn", "/small", 0, 1 << 20, false}, {"64MiB", "/big", egressBody, 3, false}} {
			name := k.name + "-" + s.name
			if !b.wanted(name) {
				continue
			}
			cmd := []string{helper, "guest", "-url", target.url + s.path, "-n", fmt.Sprint(s.n), "-budget", b.opts.budget.String()}
			if s.fresh {
				cmd = append(cmd, "-fresh")
			}
			if k.flag != "" {
				cmd = append(cmd, k.flag)
			}
			t := b.tally(name)
			t.bytes = s.bytes
			var wall time.Duration
			t.around(func() ([]time.Duration, int, error) {
				res, err := b.exec(ctx, id, proto.ExecRequest{Cmd: cmd, TimeoutMs: 300_000})
				if err != nil {
					return nil, 1, err
				}
				var g guestSamples
				if err := json.Unmarshal([]byte(res.Stdout), &g); err != nil {
					return nil, 1, err
				}
				samples := make([]time.Duration, len(g.Micros))
				for i, us := range g.Micros {
					samples[i] = time.Duration(us) * time.Microsecond
				}
				wall = time.Duration(g.WallUs) * time.Microsecond
				if g.FirstErr != "" {
					err = errors.New(g.FirstErr)
				}
				return samples, g.Errors, err
			})
			if wall > 0 {
				t.wall = wall // without the start of the client
			}
			t.done()
		}
		if err := b.c.DeleteSandbox(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// control: requests that end in the gateway and its store, with more and more
// sandboxes of others in it.
func control(ctx context.Context, b *bench) error {
	id, err := b.create(ctx, nil)
	if err != nil {
		return err
	}
	have := 0
	for _, n := range b.opts.seeds {
		key, err := seed(ctx, b.dsn, have, n)
		if err != nil {
			return err
		}
		have = n
		owner, err := b.client(key)
		if err != nil {
			return err
		}
		for _, c := range b.opts.conc {
			b.phase(ctx, fmt.Sprintf("get-n%d-c%d", n, c), load{callers: c}, func(ctx context.Context, _ int) error {
				_, err := b.c.GetSandbox(ctx, id)
				return err
			})
			// One's own few among those of others.
			b.phase(ctx, fmt.Sprintf("list-n%d-c%d", n, c), load{callers: c}, func(ctx context.Context, _ int) error {
				_, err := b.c.ListSandboxes(ctx)
				return err
			})
		}
		b.phase(ctx, fmt.Sprintf("list-own-n%d-c1", n), load{}, func(ctx context.Context, _ int) error {
			got, err := owner.ListSandboxes(ctx)
			if err == nil && len(got) != n {
				err = fmt.Errorf("%d sandboxes of %d", len(got), n)
			}
			return err
		})
		// A page of 100 from the middle.
		_, cursor, err := owner.ListSandboxPage(ctx, min(n/2, 1000), "")
		if err != nil {
			return err
		}
		b.phase(ctx, fmt.Sprintf("list-page-n%d-c1", n), load{}, func(ctx context.Context, _ int) error {
			got, _, err := owner.ListSandboxPage(ctx, 100, cursor)
			if err == nil && len(got) != min(n-n/2, 100) {
				err = fmt.Errorf("%d sandboxes in a page of %d", len(got), n)
			}
			return err
		})
		create := b.tally(fmt.Sprintf("create-n%d", n))
		err = b.times(ctx, func() error {
			var child string
			if err := create.one(func() (err error) { child, err = b.create(ctx, nil); return err }); err != nil {
				return err
			}
			return b.c.DeleteSandbox(ctx, child)
		})
		create.done()
		if err != nil {
			return err
		}
	}
	return nil
}

// topology: the same requests with the node in a process of its own.
func topology(ctx context.Context, b *bench) error {
	var id string
	var err error
	for limit := time.Now().Add(20 * time.Second); id == ""; time.Sleep(20 * time.Millisecond) {
		if id, err = b.create(ctx, nil); err != nil && time.Now().After(limit) {
			return err
		}
	}
	data := make([]byte, 1<<20)
	if err := b.c.WriteFile(ctx, id, "f", data, 0o644); err != nil {
		return err
	}
	for _, c := range b.opts.conc {
		b.phase(ctx, fmt.Sprintf("get-c%d", c), load{callers: c}, func(ctx context.Context, _ int) error {
			_, err := b.c.GetSandbox(ctx, id)
			return err
		})
		b.phase(ctx, fmt.Sprintf("true-c%d", c), load{callers: c}, func(ctx context.Context, _ int) error { return b.execTrue(ctx, id) })
	}
	b.phase(ctx, "file-get-1MiB", load{bytes: len(data)}, func(ctx context.Context, _ int) error {
		_, err := b.c.ReadFile(ctx, id, "f")
		return err
	})
	return b.c.DeleteSandbox(ctx, id)
}

// withDatabase changes the database of a postgres:// DSN.
func withDatabase(dsn, name string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", errors.New("SAFEPIT_BENCH_POSTGRES is not a postgres:// URL") // the error of Parse has the password
	}
	u.Path = "/" + name
	return u.String(), nil
}

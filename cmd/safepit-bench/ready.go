package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Danutu89/safepit/internal/runtime"
)

// readyCreates: what --ready-vms changes. The groups "ready" and "ready-off" are
// the same creates, on a server with ready VMs and on one without, so one run has
// both, in turns when there are several rounds. On Firecracker only; elsewhere
// the two are the same.
//
//	create-<size>      one after another, no more of them than ready VMs
//	create-<size>-c10  as many at once as there are ready VMs of that size
//	create-<size>-c20  twice as many: half of them find none
func readyCreates(ctx context.Context, b *bench) error {
	sizes := []struct {
		name   string
		memory int
	}{{"512M", 512}, {"8G", 8192}}
	st, err := b.readyVMs()
	if err != nil {
		return err
	}
	on := st.Limit > 0 && b.opts.runtime == "firecracker"
	for _, s := range sizes {
		if err := b.awaitTemplate(ctx, s.memory); err != nil {
			return err
		}
	}
	if on {
		for _, s := range sizes {
			if err := b.awaitReady(ctx, s.memory, warmBurst); err != nil {
				return err
			}
		}
		if st, err = b.readyVMs(); err != nil {
			return err
		}
		for _, s := range st.Sizes {
			b.record(fmt.Sprintf("%sone-ready-VM-of-%dM", b.prefix, s.MemoryMiB), s.VMs, 0, nil,
				map[string]float64{"mem_kb": float64(s.MemoryBytes) / 1024 / float64(s.VMs)})
		}
		// What the whole reserve costs: no sandbox runs now.
		used, err := b.srv.usage(true)
		if err != nil {
			return err
		}
		b.record(b.prefix+"all-ready-VMs", st.VMs, 0, nil, map[string]float64{"mem_kb": float64(used.SandboxRSS) / 1024})
	}
	for _, s := range sizes {
		for _, l := range []struct {
			suffix            string
			n, callers, times int
		}{{"", warmBurst, 1, 1}, {"-c10", warmBurst, warmBurst, 2}, {"-c20", 2 * warmBurst, 2 * warmBurst, 1}} {
			if err := b.readyBurst(ctx, "create-"+s.name+l.suffix, s.memory, l.n, l.callers, l.times, on); err != nil {
				return err
			}
		}
	}
	return nil
}

// readyBurst creates n sandboxes and deletes them, times over. It says how many
// of them were made from ready VMs, which wait for each time to be there.
func (b *bench) readyBurst(ctx context.Context, name string, memory, n, callers, times int, on bool) error {
	t := b.tally(name)
	served := int64(0)
	for range times {
		if on {
			if err := b.awaitReady(ctx, memory, warmBurst); err != nil {
				return err
			}
		}
		before, err := b.readyVMs()
		if err != nil {
			return err
		}
		ids := make([]string, n)
		t.around(func() (samples []time.Duration, failed int, first error) {
			took, errs := make([]time.Duration, n), make([]error, n)
			create := func(i int) error {
				start := time.Now()
				ids[i], errs[i] = b.createSized(ctx, memory, nil)
				took[i] = time.Since(start)
				return nil
			}
			if callers == 1 {
				for i := range n {
					_ = create(i)
				}
			} else {
				_ = parallel(n, create)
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
		after, err := b.readyVMs()
		if err != nil {
			return err
		}
		served += after.Served - before.Served
		if err := parallel(n, func(i int) error {
			if ids[i] == "" {
				return nil
			}
			return errors.Join(b.execTrue(ctx, ids[i]), b.c.DeleteSandbox(ctx, ids[i]))
		}); err != nil {
			return err
		}
	}
	t.done()
	if on {
		b.record(b.prefix+name+"/from-ready", n*times, 0, nil, map[string]float64{"ready_pct": 100 * float64(served) / float64(n*times)})
	}
	return nil
}

func (b *bench) readyVMs() (st runtime.ReadyStats, err error) {
	body, err := getBody(b.srv.procs[0].Debug + "/ready-vms")
	if err == nil {
		err = json.Unmarshal(body, &st)
	}
	return st, err
}

// awaitReady waits until n VMs with this much memory are ready.
func (b *bench) awaitReady(ctx context.Context, memory, n int) error {
	for limit := time.Now().Add(2 * time.Minute); ; {
		st, err := b.readyVMs()
		if err != nil {
			return err
		}
		for _, s := range st.Sizes {
			if s.MemoryMiB == memory && s.VMs >= n {
				return nil
			}
		}
		if time.Now().After(limit) {
			return fmt.Errorf("no %d ready VMs of %d MiB after 2 minutes: %+v", n, memory, st)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

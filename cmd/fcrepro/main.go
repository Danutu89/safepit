// Command fcrepro repeats the states() sequence of bench/compare on one server:
// forks in a row, then snapshot+restore pairs, and prints each step's time.
// Scratch tool for a diagnosis; not part of the product.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

type step struct {
	At    string  `json:"at"`
	Op    string  `json:"op"`
	I     int     `json:"i"`
	Ms    float64 `json:"ms"`
	Error string  `json:"error,omitempty"`
}

var steps []step

func timed(op string, i int, f func() error) error {
	t := time.Now()
	err := f()
	s := step{At: t.UTC().Format("15:04:05.000"), Op: op, I: i, Ms: float64(time.Since(t).Microseconds()) / 1000}
	if err != nil {
		s.Error = err.Error()
	}
	steps = append(steps, s)
	b, _ := json.Marshal(s)
	fmt.Println(string(b))
	return err
}

func main() {
	url := flag.String("url", "http://127.0.0.1:18190", "")
	pairs := flag.Int("pairs", 20, "")
	forks := flag.Int("forks", 10, "")
	writes := flag.Int("writes", 4, "64 MiB writes before, as in one_sandbox")
	flag.Parse()
	c, err := client.New(client.Config{BaseURL: *url, APIKey: strings.TrimSpace(os.Getenv("SP_KEY")), UserAgent: "fcrepro"})
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	create := func(req proto.CreateSandboxRequest) (proto.Sandbox, error) {
		req.VCPUs, req.MemoryMiB = 1, 512
		return c.CreateSandbox(ctx, req)
	}
	check := func(id string) error {
		r, err := c.Exec(ctx, id, proto.ExecRequest{Cmd: []string{"cat", "/var/tmp/mark"}})
		if err == nil && strings.TrimSpace(r.Stdout) != "kept" {
			err = fmt.Errorf("mark: %q %q", r.Stdout, r.Stderr)
		}
		return err
	}
	src, err := create(proto.CreateSandboxRequest{Template: "base"})
	if err != nil {
		panic(err)
	}
	if _, err := c.Exec(ctx, src.ID, proto.ExecRequest{Shell: "echo kept > /var/tmp/mark; sync"}); err != nil {
		panic(err)
	}
	data := make([]byte, 64<<20)
	for i := range *writes {
		rand.Read(data)
		_ = timed("write_64m", i, func() error { return c.WriteFile(ctx, src.ID, "/var/tmp/f64m", data, 0o644) })
	}
	for i := range *forks {
		var l []proto.Sandbox
		if timed("fork", i, func() error { l, err = c.ForkSandbox(ctx, src.ID, proto.ForkRequest{}); return err }) != nil {
			continue
		}
		_ = timed("fork_exec", i, func() error { return check(l[0].ID) })
		_ = timed("fork_kill", i, func() error { return c.DeleteSandbox(ctx, l[0].ID) })
	}
	for i := range *pairs {
		name := fmt.Sprintf("repro-%d-%d", time.Now().Unix(), i)
		if timed("snapshot", i, func() error {
			sn, err := c.SaveSnapshot(ctx, src.ID, proto.SaveSnapshotRequest{Name: name})
			for err == nil && sn.State == proto.SnapshotCreating {
				time.Sleep(5 * time.Millisecond)
				sn, err = c.GetSnapshot(ctx, name)
			}
			if err == nil && sn.State != proto.SnapshotReady {
				err = fmt.Errorf("snapshot %s: %s", sn.State, sn.Error)
			}
			return err
		}) != nil {
			continue
		}
		var r proto.Sandbox
		if timed("restore", i, func() error { r, err = create(proto.CreateSandboxRequest{Snapshot: name}); return err }) == nil {
			_ = timed("restore_exec", i, func() error { return check(r.ID) })
			_ = timed("restore_kill", i, func() error { return c.DeleteSandbox(ctx, r.ID) })
		}
		_ = c.DeleteSnapshot(ctx, name)
	}
	_ = c.DeleteSandbox(ctx, src.ID)
	sum := map[string][]float64{}
	errs := 0
	for _, s := range steps {
		if s.Error != "" {
			errs++
			continue
		}
		sum[s.Op] = append(sum[s.Op], s.Ms)
	}
	for _, op := range []string{"write_64m", "fork", "snapshot", "restore"} {
		v := sum[op]
		if len(v) == 0 {
			continue
		}
		slices.Sort(v)
		q := func(p float64) float64 { return v[min(len(v)-1, int(p*float64(len(v))))] }
		fmt.Printf("SUMMARY %s n=%d p50=%.1f p99=%.1f max=%.1f\n", op, len(v), q(0.5), q(0.99), v[len(v)-1])
	}
	fmt.Printf("SUMMARY errors=%d\n", errs)
}

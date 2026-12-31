package main

import (
	"context"
	"flag"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// The command changes the store beside a running server, which obeys.
func TestOwnerCommand(t *testing.T) {
	dir := t.TempDir()
	a, err := app.Start(context.Background(), app.Config{Role: "all", Runtime: "local", Domain: "safepit-cli.test", DataDir: dir, Store: "sqlite",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	owner := func(args ...string) (string, error) {
		t.Helper()
		out, _, err := runCLI(t, "", func() error { return cmdOwner(append(args, "--data-dir="+dir)) })
		return out, err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := owner(args...)
		if err != nil {
			t.Fatalf("sp owner %v: %v", args, err)
		}
		return out
	}
	c, err := cliNewClient(a.URL, a.APIKey)
	if err != nil {
		t.Fatal(err)
	}
	const id = "dev"

	must("set", id, "--max-sandboxes=1", "--max-memory=1G", "--max-disk=none", "--default=docker")
	if out := must("ls"); !strings.Contains(out, "max-sandboxes=1 max-memory=1024 max-disk=none") || !strings.Contains(out, "docker") {
		t.Errorf("%s", out)
	}
	must("set", id, "--default=docker", "--default-vcpus=2", "--default-disk=8G")
	if out := must("set", id, "--default-memory=700M"); !strings.Contains(out, "default: docker, 2 vCPUs, 700 MiB memory, 8192 MiB disk") {
		t.Errorf("%s", out)
	}
	must("set", id, "--max-sandboxes=unset", "--default=")
	if out := must("ls"); strings.Contains(out, "max-sandboxes") || !strings.Contains(out, "max-memory=1024") || strings.Contains(out, "docker") {
		t.Errorf("%s", out)
	}
	must("set", id, "--max-snapshots=3", "--max-requests=32", "--max-starts-minute=5", "--max-starts-hour=20", "--max-starts-day=40")
	must("set", id, "--max-starts-hour=unset")
	if o, err := a.Store.GetOwner(t.Context(), id); err != nil || o.Limits.MaxSnapshots == nil || *o.Limits.MaxSnapshots != 3 ||
		o.Limits.MaxRequests == nil || *o.Limits.MaxRequests != 32 || o.Limits.MaxStarts == nil || o.Limits.MaxStarts.Hour != nil ||
		o.Limits.MaxStarts.Minute == nil || *o.Limits.MaxStarts.Minute != 5 || o.Limits.MaxStarts.Day == nil || *o.Limits.MaxStarts.Day != 40 {
		t.Errorf("the limits of the account: %+v %v", o.Limits, err)
	}
	must("set", id, "--max-nodes=2")
	if out := must("ls"); !strings.Contains(out, "max-nodes=2") {
		t.Errorf("%s", out)
	}
	must("set", id, "--max-nodes=unset", "--max-snapshots=unset", "--max-requests=unset", "--max-starts-minute=unset", "--max-starts-day=unset")
	for args, want := range map[string]string{
		"--idle-pause=30m --max-run=2h..8h": "idle-pause=30m..30m max-run=2h..8h",
		"--idle-pause=0..90s":               "idle-pause=0s..1m30s max-run=2h..8h",
		"--idle-pause=1m..never":            "idle-pause=1m..never max-run=2h..8h",
	} {
		must(append([]string{"set", id, "--max-run=2h..8h"}, strings.Fields(args)...)...)
		if out := must("ls"); !strings.Contains(out, want) {
			t.Errorf("%s: %s", args, out)
		}
	}
	if out := must("set", id, "--cpu=shared"); !strings.Contains(out, " cpu=shared") {
		t.Errorf("%s", out)
	}
	if err := a.Store.LimitCPU(t.Context(), id, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out := must("ls"); !strings.Contains(out, " cpu-limited-until=") {
		t.Errorf("%s", out)
	}
	if out := must("set", id, "--egress-rate=6.25,512"); !strings.Contains(out, " egress-rate=6.25,512") {
		t.Errorf("%s", out)
	}
	if o, err := a.Store.GetOwner(t.Context(), id); err != nil || o.Limits.EgressRate == nil || *o.Limits.EgressRate != (proto.EgressRate{BytesPerSec: 6250000, BurstBytes: 536870912}) {
		t.Errorf("the limits of the account: %+v %v", o.Limits, err)
	}
	if out := must("set", id, "--own-nodes-rate=12.5,2048"); !strings.Contains(out, " egress-rate=6.25,512") || !strings.Contains(out, " own-nodes-rate=12.5,2048") {
		t.Errorf("%s", out)
	}
	if o, err := a.Store.GetOwner(t.Context(), id); err != nil || o.Limits.OwnNodesRate == nil || *o.Limits.OwnNodesRate != (proto.EgressRate{BytesPerSec: 12500000, BurstBytes: 2 << 30}) {
		t.Errorf("the limits of the account: %+v %v", o.Limits, err)
	}
	if out := must("set", id, "--idle-pause=unset", "--max-run=unset", "--cpu=unset", "--egress-rate=unset", "--own-nodes-rate=unset"); strings.Contains(out, "own-nodes-rate") || strings.Contains(out, "egress-rate") || strings.Contains(out, "idle-pause") || strings.Contains(out, "max-run") || strings.Contains(out, "cpu=") {
		t.Errorf("%s", out)
	}
	_, err = c.CreateSandbox(t.Context(), proto.CreateSandboxRequest{MemoryMiB: 2048})
	if err == nil || !strings.Contains(err.Error(), "1024") {
		t.Errorf("over the limit: %v", err)
	}
	sb, err := c.CreateSandbox(t.Context(), proto.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}

	for _, bad := range [][]string{{"set", id}, {"set"}, {"set", id, "--default=none"},
		{"suspend", id}, {"suspend", id, "--reason="}, {"resume", "nobody"}, {"set", id, "--default=base", "--default-snapshot=x"}, {"set", id, "--default-vcpus=2"},
		{"set", id, "--idle-pause=2h..1h"}, {"set", id, "--max-run=8h..2h"}} {
		if out, err := owner(bad...); err == nil {
			t.Errorf("sp owner %v: %s", bad, out)
		}
	}

	fs := flag.NewFlagSet("owner set", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	ownerTimeFlags(fs, new([]func(*store.OwnerLimits)))
	ownerCPUFlag(fs, new([]func(*store.OwnerLimits)))
	ownerEgressFlag(fs, new([]func(*store.OwnerLimits)))
	for _, bad := range []string{"--idle-pause=never", "--idle-pause=30", "--idle-pause=..", "--max-run=2h..never", "--max-run=0", "--cpu=mine", "--egress-rate=0", "--own-nodes-rate=0", "--egress-rate=x", "--egress-rate=NaN", "--egress-rate=6,-1", "--egress-rate=1e300", "--max-run=1.5s", "--max-run=-1h"} {
		if fs.Parse([]string{bad}) == nil {
			t.Errorf("%s is fine", bad)
		}
	}
	for _, bad := range []string{"-1", "x", ""} {
		if n, err := countLimit(bad); err == nil {
			t.Errorf("%q is a limit of %d", bad, n)
		}
	}

	must("suspend", id, "--reason=Contact support.")
	if _, err := c.ListSandboxes(t.Context()); err == nil || !strings.Contains(err.Error(), "Contact support.") {
		t.Errorf("a key of a suspended owner: %v", err)
	}
	if out := must("ls"); !strings.Contains(out, "Contact support.") {
		t.Errorf("%s", out)
	}
	asleep := func() bool {
		l, err := a.Store.ListSandboxes(t.Context(), id)
		return err == nil && l[0].Suspended != ""
	}
	for end := time.Now().Add(8 * time.Second); !asleep(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the sandbox still runs")
		}
	}
	must("resume", id)
	if _, err := c.GetSandbox(t.Context(), sb.ID); err != nil {
		t.Error(err)
	}
}

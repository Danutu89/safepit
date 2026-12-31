package main

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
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
	must("set", id, "--max-snapshots=unset", "--max-requests=unset", "--max-starts-minute=unset", "--max-starts-day=unset")
	_, err = c.CreateSandbox(t.Context(), proto.CreateSandboxRequest{MemoryMiB: 2048})
	if err == nil || !strings.Contains(err.Error(), "1024") {
		t.Errorf("over the limit: %v", err)
	}
	sb, err := c.CreateSandbox(t.Context(), proto.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}

	for _, bad := range [][]string{{"set", id}, {"set"}, {"set", id, "--default=none"},
		{"suspend", id}, {"suspend", id, "--reason="}, {"resume", "nobody"}, {"set", id, "--default=base", "--default-snapshot=x"}, {"set", id, "--default-vcpus=2"}} {
		if out, err := owner(bad...); err == nil {
			t.Errorf("sp owner %v: %s", bad, out)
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

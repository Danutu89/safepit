package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// ctxGVisor runs a fake runsc that, like exec.CommandContext, does nothing
// once the context is done. fail names a subcommand that fails.
func ctxGVisor(t *testing.T, fail func(cmd string) error) (*GVisor, *[]string) {
	return newCtxGVisor(t, startFakeAgent, fail)
}

func newCtxGVisor(t *testing.T, agent func(*testing.T, []string), fail func(cmd string) error) (*GVisor, *[]string) {
	t.Helper()
	base := shortTempDir(t, "spgv-")
	if err := os.MkdirAll(filepath.Join(base, "templates", "base", "rootfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	var ran []string
	g := &GVisor{
		DataDir:      filepath.Join(base, "containers"),
		TemplatesDir: filepath.Join(base, "templates"),
	}
	g.Run = func(ctx context.Context, args ...string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		cmd := args[3]
		ran = append(ran, cmd)
		if err := fail(cmd); err != nil {
			return err
		}
		agent(t, args)
		return nil
	}
	return g, &ran
}

func TestGVisorCreateCancelledRemovesContainer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	g, ran := ctxGVisor(t, func(cmd string) error {
		if cmd == "start" { // the client hangs up while the container starts
			cancel()
			return context.Canceled
		}
		return nil
	})
	if _, err := g.Create(ctx, Spec{ID: "sb1"}); err == nil {
		t.Fatal("cancelled create succeeded")
	}
	if !slices.Contains(*ran, "delete") {
		t.Fatalf("container left running: runsc ran only %v", *ran)
	}
}

// runsc start returns before the guest-agent listens; the node talks to the
// guest as soon as Create returns.
func TestGVisorCreateWaitsForTheGuest(t *testing.T) {
	late := func(t *testing.T, args []string) {
		if args[3] == "start" {
			time.AfterFunc(100*time.Millisecond, func() { startFakeAgent(t, args) })
		}
	}
	g, _ := newCtxGVisor(t, late, func(string) error { return nil })
	if _, err := g.Create(t.Context(), Spec{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	conn, err := g.Dial(t.Context(), "sb1", 10000)
	if err != nil {
		t.Fatalf("Create returned before the guest-agent listens: %v", err)
	}
	conn.Close()
}

func TestGVisorSilentGuestLeavesNothing(t *testing.T) {
	g, ran := newCtxGVisor(t, func(*testing.T, []string) {}, func(string) error { return nil })
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := g.Create(ctx, Spec{ID: "sb1"}); err == nil {
		t.Fatal("a sandbox whose guest-agent never answers was created")
	}
	if !slices.Contains(*ran, "delete") {
		t.Fatalf("container left running: runsc ran only %v", *ran)
	}
	wantNoEntries(t, g.DataDir)
}

func TestGVisorDestroyCanBeRetried(t *testing.T) {
	broken := false
	g, ran := ctxGVisor(t, func(cmd string) error {
		if broken && cmd == "delete" {
			return errors.New("runsc failed")
		}
		return nil
	})
	if _, err := g.Create(context.Background(), Spec{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	broken = true
	if err := g.Destroy(context.Background(), "sb1"); err == nil {
		t.Fatal("destroy hid the failed delete")
	}
	broken = false
	*ran = nil
	// The caller's request is already gone: the container goes anyway.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := g.Destroy(ctx, "sb1"); err != nil {
		t.Fatalf("second destroy: %v", err)
	}
	if !slices.Contains(*ran, "delete") {
		t.Fatalf("container never deleted: runsc ran only %v", *ran)
	}
	if _, err := os.Stat(filepath.Join(g.DataDir, "sb1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sandbox dir left behind: %v", err)
	}
	if err := g.Destroy(context.Background(), "sb1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("third destroy = %v, want ErrNotFound", err)
	}
}

// The node starts nothing when the proxy can't listen, so nothing else removes
// what was made for it.
func TestFailedEgressListenLeavesNothing(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("d", 120)) // no socket path is that long
	g, _ := ctxGVisor(t, func(string) error { return nil })
	g.DataDir = long
	for name, r := range map[string]EgressBinder{"gvisor": g, "firecracker": &Firecracker{DataDir: long}} {
		if ln, err := r.EgressListen("sb1"); err == nil {
			ln.Close()
			t.Fatalf("%s: listens on a path of over 120 bytes", name)
		}
		wantNoEntries(t, long)
	}
}

func TestGVisorRefusedSandboxLeavesNothing(t *testing.T) {
	g, _ := ctxGVisor(t, func(string) error { return nil })
	for name, m := range map[string]*snapshot.Manifest{
		"nil":     nil,
		"runtime": {Runtime: "firecracker"},
		"parts":   {Runtime: "gvisor"},
	} {
		ln, err := g.EgressListen(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.Restore(t.Context(), Spec{ID: name}, nil, m); err == nil {
			t.Errorf("%s: accepted", name)
		}
		ln.Close()
	}
	wantNoEntries(t, g.DataDir)
	for _, id := range []string{"", "..", "a/b"} {
		if ln, err := g.EgressListen(id); err == nil {
			ln.Close()
			t.Errorf("egress socket for the id %q", id)
		}
	}
}

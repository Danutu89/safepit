package runtime

import (
	"context"
	"errors"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/transport"
)

func client(rt Runtime, id string) *guest.Client {
	return &guest.Client{Base: "http://guest", HTTP: transport.HTTPClient(func(ctx context.Context) (net.Conn, error) {
		return rt.Dial(ctx, id, proto.VsockControlPort)
	})}
}

func TestLocalLifecycle(t *testing.T) {
	ctx := context.Background()
	l, err := NewLocal("")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(l.BaseDir)
	defer l.Close()

	if _, err := l.Create(ctx, Spec{ID: "sbtest1", Env: map[string]string{"FOO": "bar"}, EgressAddr: "tcp:127.0.0.1:9"}); err != nil {
		t.Fatal(err)
	}
	c := client(l, "sbtest1")
	res, err := c.Exec(ctx, proto.ExecRequest{Shell: "echo $FOO $SAFEPIT_SANDBOX_ID $HTTP_PROXY"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "bar sbtest1 http://127.0.0.1:9\n" {
		t.Fatalf("stdout %q", res.Stdout)
	}
	if err := c.WriteFile(ctx, "/data/a.txt", []byte("A")); err != nil {
		t.Fatal(err)
	}

	if err := l.Pause(ctx, "sbtest1"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Dial(ctx, "sbtest1", proto.VsockControlPort); !errors.Is(err, ErrPaused) {
		t.Fatalf("want ErrPaused, got %v", err)
	}
	l.Resume(ctx, "sbtest1")

	snaps, _ := snapshot.NewDisk(t.TempDir())
	m, err := l.Snapshot(ctx, "sbtest1", snaps, "s/1/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Restore(ctx, Spec{ID: "sbtest2"}, snaps, m); err != nil {
		t.Fatal(err)
	}
	b, err := client(l, "sbtest2").ReadFile(ctx, "/data/a.txt")
	if err != nil || string(b) != "A" {
		t.Fatalf("restored file: %q %v", b, err)
	}
	if err := l.Destroy(ctx, "sbtest1"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Dial(ctx, "sbtest1", proto.VsockControlPort); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestOpenAuto(t *testing.T) {
	rt, err := Open("auto", t.TempDir(), Options{})
	switch {
	case err == nil:
		defer rt.Close()
		if isLocal := rt.Name() == "local"; isLocal != (runtime.GOOS != "linux") {
			t.Fatalf("auto opened the %s runtime on %s", rt.Name(), runtime.GOOS)
		}
	case runtime.GOOS == "linux" && strings.Contains(err.Error(), "--runtime=local"):
		// Without KVM and runsc nothing on Linux isolates.
	case runtime.GOOS == "linux" && os.Geteuid() != 0 && strings.Contains(err.Error(), "the jailer needs the node to run as root"):
		// With KVM, a user who isn't root is refused rather than run unjailed.
	default:
		t.Fatal(err)
	}
	if _, err := Open("bogus", "", Options{}); err == nil {
		t.Fatal("want error for unknown runtime")
	}
}

func TestLocalKeepsTheNodesSecretsOut(t *testing.T) {
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "node-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "node-secret")
	t.Setenv("EDITOR", "vi-of-the-developer")
	l, err := NewLocal("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := l.Create(t.Context(), Spec{ID: "sbenv", Env: map[string]string{"AWS_ACCESS_KEY_ID": "users-own"}}); err != nil {
		t.Fatal(err)
	}
	res, err := client(l, "sbenv").Exec(t.Context(), proto.ExecRequest{Shell: "env"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, "node-secret") {
		t.Error("the node's own secrets are in the sandbox's environment")
	}
	for _, want := range []string{"EDITOR=vi-of-the-developer", "AWS_ACCESS_KEY_ID=users-own", "SAFEPIT_SANDBOX_ID=sbenv"} {
		if !strings.Contains(res.Stdout, want) {
			t.Errorf("%s is missing", want)
		}
	}
}

package runtime

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestServiceListen(t *testing.T) {
	f, _ := fakeFirecracker(t)
	l, err := NewLocal("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	dir, err := os.MkdirTemp("", "spgv")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	g := &GVisor{DataDir: dir, noMount: true}
	in := g.newInst(Spec{ID: "sb1"})
	if err := os.MkdirAll(in.sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		rt       ServiceBinder
		create   func() error
		upstream string
		path     func() string
	}{
		"firecracker": {f, func() error { _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); return err }, "vsock:2:10003",
			func() string { return f.layout("sb1").hostPath("v.sock_10003") }},
		"gvisor": {g, func() error { g.register(in); return nil }, "unix:/run/safepit/services.sock",
			func() string { return filepath.Join(in.sockDir, "services.sock") }},
		"local": {l, func() error { _, err := l.Create(t.Context(), Spec{ID: "sb1"}); return err }, "unix:" + filepath.Join(l.BaseDir, "sb1", "s.sock"),
			func() string { return filepath.Join(l.BaseDir, "sb1", "s.sock") }},
	} {
		if _, _, err := c.rt.ServiceListen("sb1"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: before the sandbox: %v", name, err)
		}
		if err := c.create(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for range 2 { // the second is of a node that was killed and started again
			ln, upstream, err := c.rt.ServiceListen("sb1")
			if err != nil || upstream != c.upstream {
				t.Fatalf("%s: %q, %v", name, upstream, err)
			}
			ln.(*net.UnixListener).SetUnlinkOnClose(false)
			conn, err := net.Dial("unix", c.path())
			if err != nil {
				t.Errorf("%s: %v", name, err)
			} else {
				conn.Close()
			}
			ln.Close()
		}
		// What a sandbox may put there is not followed.
		target := filepath.Join(dir, "target-"+name)
		_ = os.Remove(c.path())
		if err := os.Symlink(target, c.path()); err != nil {
			t.Fatal(err)
		}
		ln, _, err := c.rt.ServiceListen("sb1")
		if err != nil {
			t.Fatalf("%s: over a link: %v", name, err)
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Errorf("%s: a link was followed", name)
		}
		ln.Close()
	}
}

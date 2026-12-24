package runtime

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestFirecrackerEgressListen(t *testing.T) {
	dir, err := os.MkdirTemp("", "spfc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &Firecracker{DataDir: dir}
	ln, err := f.EgressListen("sb1")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	want := filepath.Join(dir, "sb1", "v.sock_10001")
	if got := ln.Addr().String(); got != want {
		t.Fatalf("listener at %q, want %q", got, want)
	}
	c, err := net.Dial("unix", want)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Stale socket file is replaced by a new listen on the same id.
	ln2, err := f.EgressListen("sb1")
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	c2, err := net.Dial("unix", want)
	if err != nil {
		t.Fatalf("dial after stale socket replace: %v", err)
	}
	c2.Close()
}

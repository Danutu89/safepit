package guest

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/servicelink"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// The agent listens where it was told, and says to the node which service each
// connection is for.
func TestServices(t *testing.T) {
	dir, err := os.MkdirTemp("", "spsvc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	root := filepath.Join(dir, "r")
	srv, err := New(Config{Root: root, StateDir: filepath.Join(dir, "state")})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	hs := httptest.NewServer(srv.ControlHandler())
	defer hs.Close()
	c := &Client{Base: hs.URL}
	node := filepath.Join(dir, "node")
	put := func(l ...proto.SandboxService) error {
		return c.PutServices(t.Context(), proto.GuestServicesRequest{Upstream: "unix:" + node, Services: l})
	}
	port := freePort(t)
	db := proto.SandboxService{Name: "db", Path: "/run/x/db.sock", TCPPort: port}
	cache := proto.SandboxService{Name: "cache", Path: "/run/cache.sock"}
	if err := put(db, cache); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(root, db.Path))
	if err != nil || st.Mode().Perm() != 0o666 {
		t.Fatalf("%v, %v", st, err)
	}

	// The node isn't there yet: the program waits for it.
	conn, err := net.Dial("unix", filepath.Join(root, db.Path))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	time.Sleep(30 * time.Millisecond)
	ln, err := net.Listen("unix", node)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accept := func(want string) net.Conn {
		t.Helper()
		_ = ln.(*net.UnixListener).SetDeadline(time.Now().Add(5 * time.Second))
		up, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		if name, err := servicelink.ReadName(up, time.Second); err != nil || name != want {
			t.Fatalf("the node was asked for %q, %v", name, err)
		}
		return up
	}
	first := accept("db")
	defer first.Close()
	tcp, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	accept("db").Close()
	// The node ended it without an end of the data: a reset.
	if _, err := tcp.Read(make([]byte, 1)); err == nil || err == io.EOF {
		t.Errorf("after the node refused: %v", err)
	}

	// Told the same again, nothing changes: the open connection goes on.
	if err := put(cache, db); err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte("hi"))
	b := make([]byte, 6)
	if _, err := io.ReadFull(first, b); err != nil || string(b[4:]) != "hi" {
		t.Errorf("the open connection: %q, %v", b, err)
	}
	// A socket that somebody deleted comes back.
	if err := os.Remove(filepath.Join(root, cache.Path)); err != nil {
		t.Fatal(err)
	}
	if err := put(cache, db); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, cache.Path)); err != nil {
		t.Error(err)
	}

	// Without the service its connections and sockets are gone.
	if err := put(cache); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(b); err == nil {
		t.Error("a service that was taken away still has a connection")
	}
	if _, err := os.Stat(filepath.Join(root, db.Path)); !os.IsNotExist(err) {
		t.Errorf("its socket: %v", err)
	}
	if c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err == nil {
		c.Close()
		t.Error("its port is still open")
	}

	// A file is not replaced.
	if err := os.WriteFile(filepath.Join(root, "run/file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = put(cache, proto.SandboxService{Name: "f", Path: "/run/file"})
	if se, ok := err.(*StatusError); !ok || se.Code != http.StatusConflict {
		t.Errorf("a path with a file: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "run/file")); string(b) != "x" {
		t.Error("the file is gone")
	}
	if err := put(proto.SandboxService{Name: "f", Path: "/run/../x"}); err == nil {
		t.Error("a path with .. was taken")
	}
}

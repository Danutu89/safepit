package node

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/servicelink"
)

// ServiceListen is on a socket beside those of the guest, which stays there as
// long as the guest does.
func (r *bindRuntime) ServiceListen(id string) (net.Listener, string, error) {
	r.mu.Lock()
	g := r.guests[id]
	r.mu.Unlock()
	if g == nil {
		return nil, "", runtime.ErrNotFound
	}
	path := filepath.Join(g.dir, "s.sock")
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	return ln, "unix:" + path, err
}

// hostSocket is a service of the host that says its name, and then what it gets.
func hostSocket(t testing.TB, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sphost")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil { // the node may be nobody there
		t.Fatal(err)
	}
	path := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.WriteString(c, name+"\n")
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return path
}

func table(rev int64, services ...proto.HostSocket) *proto.HostServiceTable {
	return &proto.HostServiceTable{Rev: rev, Services: services}
}

func forOwner(owner string, services ...proto.SandboxService) *proto.NodeServices {
	return &proto.NodeServices{Owner: owner, Services: services}
}

// talk connects to a socket of the sandbox and checks that it is the service
// want. The connection stays open.
func talk(t testing.TB, path, want string) net.Conn {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	say(t, c, want+"\n", "")
	say(t, c, "ping", "ping")
	return c
}

func say(t testing.TB, c net.Conn, want, out string) {
	t.Helper()
	_, _ = io.WriteString(c, out)
	b := make([]byte, len(want))
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(c, b); err != nil || string(b) != want {
		t.Fatalf("got %q, %v, want %q", b, err, want)
	}
}

func isClosed(t testing.TB, c net.Conn, what string) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err := c.Read(make([]byte, 1))
	var ne net.Error
	if err == nil || errors.As(err, &ne) && ne.Timeout() {
		t.Errorf("%s is still open: %v", what, err)
	}
}

func refusedAt(t testing.TB, path, what string) {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		return
	}
	defer c.Close()
	isClosed(t, c, what)
}

var dbService = proto.SandboxService{Name: "db", Path: "/run/db.sock"}

func TestHostServices(t *testing.T) {
	n, rt := newHookNode(t, Config{HibernateAfter: time.Nanosecond})
	db, other := hostSocket(t, "db"), hostSocket(t, "other")
	req := proto.NodeCreateRequest{ID: "sb1", Services: forOwner("o1", dbService)}
	req.Services.Table = table(5, proto.HostSocket{Name: "db", Socket: db, Owners: []string{"o1"}}, proto.HostSocket{Name: "other", Socket: other, Owners: []string{"*"}})
	if _, err := n.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, n, "none")
	in := func(id string) string { return filepath.Join(rt.root(id), "run/db.sock") }
	first := talk(t, in("sb1"), "db")

	// A guest that asks for what it was not given.
	e, _ := n.get("sb1")
	node := strings.TrimPrefix(e.services.Load().upstream, "unix:")
	for _, name := range []string{"other", "nope", "../db"} {
		c, err := net.Dial("unix", node)
		if err != nil {
			t.Fatal(err)
		}
		if err := servicelink.WriteName(c, name); err != nil {
			t.Fatal(err)
		}
		isClosed(t, c, name)
		c.Close()
	}
	if e, _ := n.get("none"); e.services.Load() != nil {
		t.Error("a sandbox without services has a socket for them")
	}

	// Copies have the same, and so does the sandbox after it slept.
	if _, err := n.Fork(t.Context(), "sb1", "copy"); err != nil {
		t.Fatal(err)
	}
	talk(t, in("copy"), "db")
	many, err := n.ForkMany(t.Context(), "sb1", []proto.NodeForkRequest{{NewID: "m1"}, {NewID: "m2"}})
	if err != nil || len(many) != 2 {
		t.Fatal(many, err)
	}
	talk(t, in("m2"), "db")
	hibernate(t, n, "sb1")
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	isClosed(t, first, "a connection from before it slept")
	first = talk(t, in("sb1"), "db")

	// An older table changes nothing; a newer one at once, also for what is open.
	n.setServices(table(4), 0)
	talk(t, in("sb1"), "db")
	n.setServices(table(6, proto.HostSocket{Name: "db", Socket: db, Owners: []string{"o1", "o2"}}), 0)
	say(t, first, "still", "still")
	n.setServices(table(7, proto.HostSocket{Name: "db", Socket: other, Owners: []string{"o1"}}), 0)
	isClosed(t, first, "a connection to the old socket")
	first = talk(t, in("sb1"), "other")
	n.setServices(table(8, proto.HostSocket{Name: "db", Socket: other, Owners: []string{"o2"}}), 0)
	isClosed(t, first, "a connection of an owner who lost the service")
	refusedAt(t, in("sb1"), "a new connection of an owner who lost the service")

	// The store of the gateway went back to a copy, which it knows from us.
	n.setServices(table(2, proto.HostSocket{Name: "db", Socket: db, Owners: []string{"*"}}), 8)
	first = talk(t, in("sb1"), "db")
	if err := n.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	isClosed(t, first, "a connection of a deleted sandbox")
}

func TestHostServiceConnections(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	req := proto.NodeCreateRequest{ID: "sb1", Services: forOwner("o1", dbService)}
	req.Services.Table = table(1, proto.HostSocket{Name: "db", Socket: hostSocket(t, "db"), Owners: []string{"o1"}})
	if _, err := n.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rt.root("sb1"), "run/db.sock")
	var open []net.Conn
	for range maxServiceConns {
		open = append(open, talk(t, path, "db"))
	}
	start := time.Now()
	refusedAt(t, path, "one connection too many")
	if d := time.Since(start); d > time.Second {
		t.Errorf("it waited for %s", d)
	}
	open[0].Close()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) { // the place is free in a moment
		c, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Read(make([]byte, 1))
		c.Close()
		if err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("no place after a connection was closed")
		}
	}
}

// A node that starts again takes the services back with its VMs, before any
// gateway talks to it. A program that connects meanwhile only waits.
func TestHostServicesAfterARestart(t *testing.T) {
	for _, how := range []string{"stopped", "killed"} {
		t.Run(how, func(t *testing.T) {
			d, m := newHostDisk(t), newKeptMachine(t)
			n := startKept(t, d, m)
			db := hostSocket(t, "db")
			req := proto.NodeCreateRequest{ID: "sb1", Services: forOwner("o1", dbService)}
			req.Services.Table = table(3, proto.HostSocket{Name: "db", Socket: db, Owners: []string{"o1"}})
			if _, err := n.Create(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(n.rt.root("sb1"), "run/db.sock")
			open := talk(t, path, "db")
			if how == "killed" {
				d = n.kill(t)
				e, _ := n.get("sb1") // the kernel does this
				e.closeServices()
			} else if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			isClosed(t, open, "a connection through the node that is gone")
			waiting, err := net.Dial("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			defer waiting.Close()
			time.Sleep(50 * time.Millisecond)
			n = startKept(t, d, m)
			if rev := n.services.rev(); rev != 3 {
				t.Errorf("the table is number %d", rev)
			}
			say(t, waiting, "db\n", "")
			talk(t, path, "db")
		})
	}
}

func TestHostServicesNeedANewAgent(t *testing.T) {
	n, rt := newHookNode(t, Config{})
	rt.wrap = func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/services" {
				http.NotFound(w, r)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	_, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", Services: forOwner("o1", dbService)})
	if err == nil || !strings.Contains(err.Error(), "too old for host services") {
		t.Errorf("an old agent: %v", err)
	}
	if ids := rt.ids(); len(ids) != 0 {
		t.Errorf("%v is still there", ids)
	}
	mustCreate(t, n, "sb2")
	for name, bad := range map[string]proto.SandboxService{"path": {Name: "db", Path: "run"}, "name": {Name: "a/b", Path: "/a"}} {
		if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb3", Services: forOwner("o1", bad)}); err == nil {
			t.Errorf("a bad %s was taken", name)
		}
	}
	mustCreate(t, n, "sb3") // the id is free
}

func TestDamagedServiceTable(t *testing.T) {
	d := newHostDisk(t)
	if err := os.MkdirAll(d.state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.state, servicesFile), bytes.Repeat([]byte("{"), 9), 0o600); err != nil {
		t.Fatal(err)
	}
	n, _, log := d.start(t, Config{})
	if n.services.rev() != 0 || !strings.Contains(log, "services of the host are unknown") {
		t.Errorf("%s", log)
	}
	n.setServices(table(1), anyRev)
	st, err := os.Stat(filepath.Join(d.state, servicesFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Error(fmt.Sprint(st, err))
	}
}

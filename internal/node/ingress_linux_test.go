package node

import (
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestIngressStaysThroughARebuild(t *testing.T) {
	n, rt := newRebuildNode(t, Config{Ingress: IngressConfig{Dir: shortDir(t)}})
	path := withIngress(t, n, "sb1", echoServer(t))
	wantEcho(t, path)
	if _, err := n.Rebuild("sb1", proto.RebuildRequest{}); err != nil {
		t.Fatal(err)
	}
	if r := awaitRebuild(t, n, "sb1"); r.State != proto.RebuildDone {
		t.Fatalf("%+v", r)
	}
	if ids := rt.ids(); len(ids) != 1 || ids[0] == "sb1" {
		t.Fatalf("in the runtime: %v", ids)
	}
	if s, _ := n.Get("sb1"); s.Ingress == nil || s.Ingress.Socket != path {
		t.Fatalf("ingress: %+v", s.Ingress)
	}
	wantEcho(t, path)
}

// connectAs connects to a socket with the rights of another user.
func connectAs(uid, gid int, path string) error {
	res := make(chan error)
	go func() {
		// The kernel looks at the thread, which ends with this goroutine.
		goruntime.LockOSThread()
		if _, _, e := unix.RawSyscall(unix.SYS_SETGROUPS, 0, 0, 0); e != 0 {
			res <- e
			return
		}
		if err := errors.Join(unix.Setfsgid(gid), unix.Setfsuid(uid)); err != nil {
			res <- err
			return
		}
		fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
		if err == nil {
			err = unix.Connect(fd, &unix.SockaddrUnix{Name: path})
			unix.Close(fd)
		}
		res <- err
	}()
	return <-res
}

func TestIngressOtherUsers(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root, to be other users")
	}
	const group, nobody = 65533, 65534
	top := shortDir(t)
	os.Chmod(top, 0o755) // what keeps others out is the node's own directory
	for _, x := range []struct {
		dir, group string
		in         bool
	}{{"group", "65533", true}, {"none", "", false}} {
		n, _ := newHookNode(t, Config{Ingress: IngressConfig{Dir: filepath.Join(top, x.dir), Group: x.group}})
		path := withIngress(t, n, "sb1", echoServer(t))
		if err := connectAs(0, 0, path); err != nil {
			t.Errorf("%s: root: %v", x.dir, err)
		}
		if err := connectAs(nobody, group, path); (err == nil) != x.in || !x.in && !errors.Is(err, unix.EACCES) {
			t.Errorf("%s: a user of the group: %v", x.dir, err)
		}
		if err := connectAs(nobody, nobody, path); !errors.Is(err, unix.EACCES) {
			t.Errorf("%s: another user: %v", x.dir, err)
		}
		// Nor by the socket's own mode, if the directory were open.
		os.Chmod(filepath.Dir(path), 0o755)
		if err := connectAs(nobody, nobody, path); !errors.Is(err, unix.EACCES) {
			t.Errorf("%s: another user, past the directory: %v", x.dir, err)
		}
	}
}

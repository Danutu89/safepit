//go:build linux

package transport

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

// The connections of the guest's listener let the host send vsockBuffer before
// it has to wait.
func TestVsockListenerHasALargeBuffer(t *testing.T) {
	ln, err := listenVsock(unix.VMADDR_PORT_ANY)
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EACCES) {
		t.Skipf("AF_VSOCK is not available in this sandbox/kernel: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	size := func(name string, sc interface {
		Control(func(uintptr)) error
	}) {
		t.Helper()
		var got uint64
		var gerr error
		if err := sc.Control(func(fd uintptr) {
			got, gerr = unix.GetsockoptUint64(int(fd), unix.AF_VSOCK, unix.SO_VM_SOCKETS_BUFFER_SIZE)
		}); err != nil || gerr != nil {
			t.Fatalf("%s: %v %v", name, err, gerr)
		}
		if got != vsockBuffer {
			t.Errorf("%s: buffer = %d, want %d", name, got, vsockBuffer)
		}
	}
	l := ln.(*vsockListener)
	rc, err := l.f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	size("listener", rc)

	port := l.addr.port
	c, err := DialVsock(t.Context(), unix.VMADDR_CID_LOCAL, port)
	if err != nil {
		t.Skipf("no vsock loopback here: %v", err)
	}
	defer c.Close()
	in, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if rc, err = in.(*vsockConn).f.SyscallConn(); err != nil {
		t.Fatal(err)
	}
	size("accepted connection", rc)
}

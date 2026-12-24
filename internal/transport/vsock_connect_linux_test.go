//go:build linux

package transport

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// pendingSocket is a socket that never becomes writable, like a connect that
// nobody answers.
func pendingSocket(t *testing.T) *os.File {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fds[1]) })
	b := make([]byte, 64<<10)
	for {
		if _, err := unix.Write(fds[0], b); errors.Is(err, unix.EAGAIN) {
			f := os.NewFile(uintptr(fds[0]), "pending")
			t.Cleanup(func() { f.Close() })
			return f
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

// A cancelled dial ends at once, also when its context has a later deadline.
func TestVsockConnectCanBeCanceled(t *testing.T) {
	f := pendingSocket(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	time.AfterFunc(20*time.Millisecond, cancel)
	start := time.Now()
	if err := waitVsockConnect(ctx, f); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("the cancelled dial ended after %s", d)
	}
}

func TestVsockConnectDeadline(t *testing.T) {
	f := pendingSocket(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := waitVsockConnect(ctx, f); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v", err)
	}
}

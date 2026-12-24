//go:build linux

package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestVsockLoopback exercises real AF_VSOCK on Linux over the local CID (1):
// listen, dial, echo with CloseWrite, and Close unblocking Accept.
func TestVsockLoopback(t *testing.T) {
	port := uint32(20000 + (time.Now().UnixNano() & 0x7fff))
	var ln net.Listener
	var err error
	for i := 0; i < 16; i++ {
		ln, err = Listen(fmt.Sprintf("vsock:%d", port+uint32(i)))
		if err == nil {
			break
		}
		if errors.Is(err, unix.EADDRINUSE) {
			continue
		}
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EACCES) {
			t.Skipf("AF_VSOCK is not available in this sandbox/kernel: %v", err)
		}
		t.Fatalf("vsock listen: %v", err)
	}
	if err != nil {
		t.Skipf("no free vsock port: %v", err)
	}
	defer ln.Close()

	acceptErr := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		b, err := io.ReadAll(c) // reads until the client's CloseWrite
		if err != nil {
			acceptErr <- err
			return
		}
		_, err = c.Write(b)
		acceptErr <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, fmt.Sprintf("vsock:%d:%d", unix.VMADDR_CID_LOCAL, port))
	if err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.ENODEV) || errors.Is(err, unix.EACCES) {
			ln.Close()
			<-acceptErr
			t.Skipf("no vsock loopback transport in this sandbox/kernel: %v", err)
		}
		t.Fatalf("vsock dial: %v", err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatalf("vsock write: %v", err)
	}
	cw, ok := c.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("vsock conn does not implement CloseWrite")
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	got, err := io.ReadAll(c)
	if err != nil || string(got) != "ping" {
		t.Fatalf("vsock echo = %q, %v", got, err)
	}
	c.Close()
	if err := <-acceptErr; err != nil {
		t.Fatalf("accept side: %v", err)
	}

	// Close unblocks Accept.
	ln2, err := Listen(fmt.Sprintf("vsock:%d", port+100))
	if err != nil {
		t.Skipf("second vsock listen unavailable: %v", err)
	}
	unblocks := make(chan error, 1)
	go func() {
		_, err := ln2.Accept()
		unblocks <- err
	}()
	time.Sleep(50 * time.Millisecond)
	ln2.Close()
	select {
	case err := <-unblocks:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept after Close = %v, want net.ErrClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Accept did not unblock after Close")
	}
}

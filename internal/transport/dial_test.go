package transport

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Addresses come from flags and from the boot arguments of a guest: a wrong
// one is refused with what is wrong in it.
func TestBadAddresses(t *testing.T) {
	for addr, want := range map[string]string{
		"nope":        "scheme:target",
		"unix:":       "scheme:target",
		"udp:x":       "udp",
		"vsock:nope":  "CID:PORT",
		"vsock:x:1":   `cid "x"`,
		"vsock:-1:1":  `cid "-1"`,
		"vsock:2:x":   `port "x"`,
		"vsock:2:0":   `port "0"`,
		"vsock:2:1:1": `port "1:1"`,
	} {
		c, err := Dial(t.Context(), addr)
		if err == nil {
			c.Close()
			t.Errorf("Dial(%q) worked", addr)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("Dial(%q) = %v, want %q in it", addr, err, want)
		}
	}
	for addr, want := range map[string]string{
		"vsock:x":           `port "x"`,
		"vsock:99999999999": `port "99999999999"`,
		"udp:x":             "udp",
	} {
		ln, err := Listen(addr)
		if err == nil {
			ln.Close()
			t.Errorf("Listen(%q) worked", addr)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("Listen(%q) = %v, want %q in it", addr, err, want)
		}
	}
}

func TestTCPListenDial(t *testing.T) {
	ln, err := Listen("tcp:127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			io.WriteString(c, "hello")
			c.Close()
		}
	}()
	c, err := Dial(t.Context(), "tcp:"+ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if b, err := io.ReadAll(c); err != nil || string(b) != "hello" {
		t.Errorf("got %q, %v", b, err)
	}
}

// A VMM that is not there, hangs up or refuses is an error, and the connection
// to it is closed.
func TestFirecrackerHandshakeFails(t *testing.T) {
	if _, err := DialFirecrackerVsock(t.Context(), filepath.Join(shortDir(t), "none.sock"), 1); err == nil {
		t.Error("connected to a socket that isn't there")
	}
	t.Run("gone", func(t *testing.T) {
		host, vmm := net.Pipe()
		vmm.Close()
		if _, err := FirecrackerHandshake(t.Context(), host, 1); err == nil || !strings.Contains(err.Error(), "handshake") {
			t.Errorf("err = %v", err)
		}
		if _, err := host.Write([]byte("x")); err == nil {
			t.Error("the connection is still open")
		}
	})
	t.Run("refused", func(t *testing.T) {
		host, vmm := net.Pipe()
		defer vmm.Close()
		go func() {
			bufio.NewReader(vmm).ReadString('\n')
			io.WriteString(vmm, "NO "+strings.Repeat("x", 500)+"\n")
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := FirecrackerHandshake(ctx, host, 1)
		if err == nil || !strings.Contains(err.Error(), "refused") || len(err.Error()) > 300 {
			t.Errorf("err = %v, want a short refusal", err)
		}
		if _, err := host.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("the connection is still open: %v", err)
		}
	})
}

// What runs in a sandbox chooses the status of its answer, also one that
// net/http can't write.
func TestCheckStatus(t *testing.T) {
	for code, ok := range map[int]bool{0: false, 42: false, 99: false, 100: true, 200: true, 599: true} {
		if err := CheckStatus(&http.Response{StatusCode: code, Status: http.StatusText(code)}); (err == nil) != ok {
			t.Errorf("status %d: %v", code, err)
		}
	}
}

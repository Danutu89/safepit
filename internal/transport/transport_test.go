package transport

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "spt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestUnixListenDial(t *testing.T) {
	sock := filepath.Join(shortDir(t), "a.sock")
	ln, err := Listen("unix:" + sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		io.Copy(c, c)
		c.Close()
	}()
	c, err := Dial(context.Background(), "unix:"+sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte("ping\n"))
	line, _ := bufio.NewReader(c).ReadString('\n')
	if line != "ping\n" {
		t.Fatalf("got %q", line)
	}
}

func TestBadVsockAddress(t *testing.T) {
	if _, err := Dial(context.Background(), "vsock:nope"); err == nil {
		t.Fatal("want error for bad vsock dial address")
	}
	if _, err := Listen("nope"); err == nil {
		t.Fatal("want error for bad address")
	}
}

// A fake Firecracker vsock muxer: answers the CONNECT handshake.
func TestFirecrackerHandshake(t *testing.T) {
	sock := filepath.Join(shortDir(t), "v.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		line, _ := br.ReadString('\n')
		if strings.TrimSpace(line) != "CONNECT 10000" {
			c.Write([]byte("NO\n"))
			return
		}
		c.Write([]byte("OK 1073741824\nhello"))
	}()
	c, err := DialFirecrackerVsock(context.Background(), sock, 10000)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b, _ := io.ReadAll(c)
	if string(b) != "hello" {
		t.Fatalf("got %q", b)
	}
}

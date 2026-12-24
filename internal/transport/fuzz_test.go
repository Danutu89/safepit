package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// FuzzFirecrackerHandshake answers CONNECT with any bytes, cut anywhere: only
// a short "OK …" line opens the connection, and what follows it is the guest's,
// to the byte.
func FuzzFirecrackerHandshake(f *testing.F) {
	f.Add([]byte("OK 1073741824\nhello"), uint16(3), uint32(10000))
	f.Add([]byte("OK 1\n"), uint16(0), uint32(1))
	f.Add([]byte("OK 1\nOK 2\n\n"), uint16(5), uint32(1))
	f.Add([]byte("NO\n"), uint16(1), uint32(1))
	f.Add([]byte("OK"), uint16(1), uint32(1))
	f.Add([]byte("ok 1\nx"), uint16(1), uint32(1))
	f.Add([]byte("OK "+strings.Repeat("1", 1<<16)+"\nx"), uint16(9), uint32(1))
	f.Fuzz(func(t *testing.T, answer []byte, cut uint16, port uint32) {
		host, vmm := net.Pipe()
		asked := make(chan string, 1)
		go func() {
			defer vmm.Close()
			b := make([]byte, 64)
			n, _ := vmm.Read(b)
			asked <- string(b[:n])
			at := min(int(cut), len(answer))
			if _, err := vmm.Write(answer[:at]); err == nil {
				vmm.Write(answer[at:])
			}
		}()
		c, err := FirecrackerHandshake(context.Background(), host, port)
		line, rest, whole := bytes.Cut(answer, []byte("\n"))
		want := whole && bytes.HasPrefix(line, []byte("OK ")) && len(line) < 4096
		if (err == nil) != want {
			t.Fatalf("answer %.80q (line of %d bytes): %v", answer, len(line), err)
		}
		if q := <-asked; !strings.HasPrefix(q, "CONNECT ") || strings.Count(q, "\n") != 1 {
			t.Fatalf("asked %q", q)
		}
		if err != nil {
			if len(err.Error()) > 600 {
				t.Fatalf("an error of %d bytes", len(err.Error()))
			}
			return
		}
		defer c.Close()
		if got, err := io.ReadAll(c); err != nil || !bytes.Equal(got, rest) {
			t.Fatalf("read %q, want %q (%v)", got, rest, err)
		}
	})
}

func TestFirecrackerHandshakeEndsWithItsContext(t *testing.T) {
	host, vmm := net.Pipe()
	defer vmm.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		vmm.Read(make([]byte, 64))
		cancel()
	}()
	start := time.Now()
	if _, err := FirecrackerHandshake(ctx, host, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
}

package servicelink

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"math/rand"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// pair returns the two ends of a Unix socket connection.
func pair(t testing.TB) (a, b *net.UnixConn) {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); got <- c }()
	c, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s := <-got
	t.Cleanup(func() { c.Close(); s.Close() })
	return c.(*net.UnixConn), s.(*net.UnixConn)
}

// joined is a program and a service with both ends of a link between them.
func joined(t testing.TB) (app, service *net.UnixConn, ends chan error) {
	t.Helper()
	app, guestApp := pair(t)
	guestLink, hostLink := pair(t)
	hostService, service := pair(t)
	ends = make(chan error, 2)
	go func() { ends <- Join(guestApp, guestLink) }()
	go func() { ends <- Join(hostService, hostLink) }()
	return app, service, ends
}

func inTime(t *testing.T, ends chan error, bad bool) {
	t.Helper()
	for range 2 {
		select {
		case err := <-ends:
			if (err != nil) != bad {
				t.Errorf("ended with %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a link did not end")
		}
	}
}

func TestHalfCloseGoesThrough(t *testing.T) {
	app, service, ends := joined(t)
	_, _ = app.Write([]byte("question"))
	start := time.Now()
	app.CloseWrite()
	// The service sees the end, and can still answer.
	b, err := io.ReadAll(service)
	if err != nil || string(b) != "question" {
		t.Fatalf("the service got %q, %v", b, err)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("the end took %s", d)
	}
	time.Sleep(20 * time.Millisecond)
	_, _ = service.Write([]byte("answer"))
	service.Close()
	if b, err := io.ReadAll(app); err != nil || string(b) != "answer" {
		t.Fatalf("the program got %q, %v", b, err)
	}
	inTime(t, ends, false)
}

func TestServiceThatEndsFirst(t *testing.T) {
	app, service, ends := joined(t)
	_, _ = service.Write([]byte("bye"))
	service.CloseWrite()
	if b, err := io.ReadAll(app); err != nil || string(b) != "bye" {
		t.Fatalf("the program got %q, %v", b, err)
	}
	_, _ = app.Write([]byte("late"))
	app.Close()
	if b, _ := io.ReadAll(service); string(b) != "late" {
		t.Errorf("the service got %q", b)
	}
	inTime(t, ends, false)
}

// A link that breaks is no end of the data.
func TestBrokenLink(t *testing.T) {
	app, guestApp := pair(t)
	guestLink, hostLink := pair(t)
	ends := make(chan error, 1)
	go func() { ends <- Join(guestApp, guestLink) }()
	hostLink.Close()
	if err := <-ends; err == nil {
		t.Error("a broken link ended in order")
	}
	if _, err := app.Read(make([]byte, 1)); err == nil {
		t.Error("the program is still connected")
	}
}

func TestMuchBothWays(t *testing.T) {
	app, service, ends := joined(t)
	data := make([]byte, 5<<20)
	rand.New(rand.NewSource(1)).Read(data)
	want := sha256.Sum256(data)
	send := func(c *net.UnixConn) {
		r := rand.New(rand.NewSource(2))
		for b := data; len(b) > 0; {
			n := min(len(b), 1+r.Intn(40_000))
			_, _ = c.Write(b[:n])
			b = b[n:]
		}
		c.CloseWrite()
	}
	go send(app)
	go send(service)
	sums := make(chan [32]byte, 2)
	for _, c := range []net.Conn{app, service} {
		go func() { b, _ := io.ReadAll(c); sums <- sha256.Sum256(b) }()
	}
	for range 2 {
		if got := <-sums; got != want {
			t.Error("the data changed on its way")
		}
	}
	inTime(t, ends, false)
}

// chunks reads what is in it n bytes at a time.
type chunks struct {
	b []byte
	n int
}

func (c *chunks) Read(p []byte) (int, error) {
	if len(c.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.b[:min(c.n, len(c.b))])
	c.b = c.b[n:]
	return n, nil
}

// Frames come cut anywhere, and several at once.
func TestUnpackPieces(t *testing.T) {
	stream := []byte("\x00\x00\x00\x03abc\x00\x00\x00\x01d\x00\x00\x00\x02ef\x00\x00\x00\x00")
	for n := 1; n <= len(stream); n++ {
		a, b := pair(t)
		if err := unpack(a, &chunks{b: stream, n: n}); err != nil {
			t.Fatalf("%d bytes at a time: %v", n, err)
		}
		a.Close()
		if got, _ := io.ReadAll(b); string(got) != "abcdef" {
			t.Errorf("%d bytes at a time: %q", n, got)
		}
	}
	for name, bad := range map[string]string{
		"cut in the data": "\x00\x00\x00\x03ab", "cut in the length": "\x00\x00", "no end": "\x00\x00\x00\x01a",
		"too long": "\xff\xff\xff\xffa", "data after the end": "\x00\x00\x00\x00\x00",
	} {
		a, _ := pair(t)
		if err := unpack(a, &chunks{b: []byte(bad), n: 100}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestName(t *testing.T) {
	a, b := pair(t)
	if err := WriteName(a, "mysql"); err != nil {
		t.Fatal(err)
	}
	_, _ = a.Write([]byte("x"))
	if name, err := ReadName(b, time.Second); err != nil || name != "mysql" {
		t.Fatalf("%q, %v", name, err)
	}
	if got := make([]byte, 1); !func() bool { _, err := b.Read(got); return err == nil && got[0] == 'x' }() {
		t.Error("the byte after the name is gone")
	}
	if WriteName(a, "") == nil || WriteName(a, string(bytes.Repeat([]byte("a"), 65))) == nil {
		t.Error("a bad name was written")
	}
	_, _ = a.Write([]byte{0, 0, 1, 0})
	if _, err := ReadName(b, time.Second); err == nil {
		t.Error("a name of 256 bytes was read")
	}
	if _, err := ReadName(b, 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
			t.Errorf("a silent guest: %v", err)
		}
	}
}

// BenchmarkRoundTrip is a small query and its answer: direct, and with the relay
// in between. Both ends of the relay are in this process, with a Unix socket in
// the place of the vsock.
func BenchmarkRoundTrip(b *testing.B) {
	for _, bm := range []struct {
		name    string
		connect func(testing.TB) (app, service *net.UnixConn)
	}{
		{"direct", pair},
		{"relay", func(t testing.TB) (*net.UnixConn, *net.UnixConn) { app, service, _ := joined(t); return app, service }},
	} {
		b.Run(bm.name, func(b *testing.B) {
			app, service := bm.connect(b)
			go func() { // 64 bytes in, 512 out
				in, out := make([]byte, 64), make([]byte, 512)
				for {
					if _, err := io.ReadFull(service, in); err != nil {
						return
					}
					if _, err := service.Write(out); err != nil {
						return
					}
				}
			}()
			out, in := make([]byte, 64), make([]byte, 512)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := app.Write(out); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(app, in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

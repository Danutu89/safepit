package ws

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func echo(t *testing.T, max int) (*httptest.Server, chan error) {
	ended := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r, max)
		if err != nil {
			return
		}
		defer c.Close(CloseNormal, "")
		for {
			m, text, err := c.Read()
			if err != nil {
				ended <- err
				return
			}
			if text {
				_ = c.WriteText(m)
			} else {
				_ = c.Write(m)
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, ended
}

func TestEcho(t *testing.T) {
	srv, ended := echo(t, 1<<20)
	c, err := Dial(t.Context(), &http.Transport{}, srv.URL, nil, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, 1, 125, 126, 65535, 65536, 1 << 20} {
		want := bytes.Repeat([]byte{7}, n)
		if err := c.Write(want); err != nil {
			t.Fatal(err)
		}
		if got, text, err := c.Read(); err != nil || text || !bytes.Equal(got, want) {
			t.Fatalf("%d bytes: got %d, text %v, %v", n, len(got), text, err)
		}
	}
	_ = c.WriteText([]byte("héllo"))
	if got, text, err := c.Read(); err != nil || !text || string(got) != "héllo" {
		t.Fatalf("text: %q %v %v", got, text, err)
	}
	c.Close(CloseNormal, "bye")
	var ce *CloseError
	if err := <-ended; !errors.As(err, &ce) || ce.Code != CloseNormal || ce.Reason != "bye" {
		t.Errorf("the server saw %v", err)
	}
}

func TestTooBig(t *testing.T) {
	srv, _ := echo(t, 10)
	c, err := Dial(t.Context(), &http.Transport{}, srv.URL, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Write(make([]byte, 11))
	var ce *CloseError
	if _, _, err := c.Read(); !errors.As(err, &ce) || ce.Code != CloseTooBig {
		t.Errorf("err = %v", err)
	}
}

// The example of RFC 6455, by hand: a fragmented message with a ping inside.
func TestWire(t *testing.T) {
	srv, _ := echo(t, 100)
	n, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	_ = n.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.WriteString(n, "GET / HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: keep-alive, Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	r := bufio.NewReader(n)
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.StatusCode != 101 || resp.Header.Get("Sec-WebSocket-Accept") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("answer: %+v %v", resp, err)
	}
	zero := "\x00\x00\x00\x00" // a mask that changes nothing
	_, _ = io.WriteString(n, "\x01\x82"+zero+"ab"+"\x89\x81"+zero+"p"+"\x80\x81"+zero+"c")
	want := "\x8a\x01p" + "\x81\x03abc"
	got := make([]byte, len(want))
	if _, err := io.ReadFull(r, got); err != nil || string(got) != want {
		t.Fatalf("got %q, %v", got, err)
	}
	// What a client does not mask is refused.
	_, _ = io.WriteString(n, "\x82\x01a")
	if b, err := io.ReadAll(r); err != nil || !strings.HasPrefix(string(b), "\x88") || b[2] != 1002>>8 || b[3] != 1002&0xFF {
		t.Errorf("got %q, %v", b, err)
	}
}

func TestKeepAlive(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	go func() { _, _ = io.Copy(io.Discard, b) }() // takes the pings, never answers
	c := newConn(bufio.NewReader(a), a, false, 10)
	done := make(chan struct{})
	go func() { c.KeepAlive(10 * time.Millisecond); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for a peer that is gone")
	}
	if _, _, err := c.Read(); err == nil {
		t.Error("read from it")
	}
}

func TestNotAnUpgrade(t *testing.T) {
	srv, _ := echo(t, 10)
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("status %s", resp.Status)
	}
}

// Pings don't keep Read from the messages while a write waits: what the other
// side sends may have to be read before it takes that. Only the last is answered.
func TestPingWhileAWriteWaits(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := newConn(bufio.NewReader(a), a, false, 100)
	defer a.Close()
	wrote := make(chan error, 1)
	go func() { wrote <- c.Write([]byte("typed")) }()
	got := make([]byte, len("\x82\x05typed\x8a\x013"))
	if _, err := io.ReadFull(b, got[:1]); err != nil { // the write goes on
		t.Fatal(err)
	}
	go func() {
		for _, p := range []string{"1", "2", "3"} {
			_, _ = io.WriteString(b, "\x89\x81\x00\x00\x00\x00"+p)
		}
		_, _ = io.WriteString(b, "\x82\x81\x00\x00\x00\x00m")
	}()
	read := make(chan string, 1)
	go func() { m, _, _ := c.Read(); read <- string(m) }()
	select {
	case m := <-read:
		if m != "m" {
			t.Errorf("read %q", m)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a ping holds up what comes after it")
	}
	_ = b.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(b, got[1:]); err != nil || string(got) != "\x82\x05typed\x8a\x013" {
		t.Errorf("got %q, %v", got, err)
	}
	if err := <-wrote; err != nil {
		t.Error(err)
	}
}

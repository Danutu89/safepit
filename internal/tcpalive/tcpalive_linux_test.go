package tcpalive

import (
	"crypto/tls"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// mute makes the kernel drop what arrives for c before it answers, like a
// network that lost it without a word: it wants a TTL that nothing here is sent
// with. The returned function ends that.
func mute(t *testing.T, c net.Conn) func() {
	t.Helper()
	raw, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	set := func(minTTL int) {
		var serr error
		if err := raw.Control(func(fd uintptr) {
			serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MINTTL, minTTL)
		}); err != nil || serr != nil {
			t.Fatal(err, serr)
		}
	}
	set(255)
	return func() { set(0) }
}

func pair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	a, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

func waitSilent(t *testing.T, c net.Conn, want bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); Silent(c) != want; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("silent is still %v", !want)
		}
	}
}

// A connection turns silent soon, but lives: what was sent into it meanwhile
// arrives when the network is back.
func TestSilentConnectionSurvivesAnOutage(t *testing.T) {
	was := keepAlive
	keepAlive.Idle, keepAlive.Interval = time.Second, time.Second
	t.Cleanup(func() { keepAlive = was })

	a, b := pair(t)
	if !Watch(a) {
		t.Fatal("can't watch a TCP connection")
	}
	if Silent(a) {
		t.Fatal("silent from the start")
	}
	unmute := mute(t, b)
	waitSilent(t, a, true)
	unmute()
	waitSilent(t, a, false)

	unmute = mute(t, b)
	waitSilent(t, a, true)
	if _, err := a.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	unmute()
	b.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.ReadFull(b, make([]byte, 1)); err != nil {
		t.Fatalf("what was sent during the outage: %v", err)
	}
}

// A connection that the kernel gave up is not silent but dead, or a gateway
// would keep it parked for good instead of dropping it at its first use.
func TestDeadConnectionIsNotSilent(t *testing.T) {
	was := keepAlive
	keepAlive.Idle, keepAlive.Interval, keepAlive.Count = time.Second, time.Second, 4
	t.Cleanup(func() { keepAlive = was })

	a, b := pair(t)
	if !Watch(a) {
		t.Fatal("can't watch a TCP connection")
	}
	mute(t, b)
	waitSilent(t, a, true)
	waitSilent(t, a, false)
	if _, err := a.Write([]byte("x")); err == nil {
		t.Error("written into a dead connection")
	}
}

// Asking more often must not end a connection sooner than Go's defaults do
// (15 s idle, 9 questions 15 s apart): commands run on these connections.
func TestWatchGivesUpNoSoonerThanBefore(t *testing.T) {
	if got := keepAlive.Idle + time.Duration(keepAlive.Count)*keepAlive.Interval; got < 150*time.Second {
		t.Errorf("a connection ends after %s without an answer", got)
	}
	a, _ := pair(t)
	c := tls.Client(a, &tls.Config{}) // the option is on the connection under TLS
	if !Watch(c) {
		t.Fatal("can't watch a TLS connection")
	}
	raw, _ := a.(*net.TCPConn).SyscallConn()
	raw.Control(func(fd uintptr) {
		for opt, want := range map[int]int{unix.TCP_KEEPIDLE: 4, unix.TCP_KEEPINTVL: 2, unix.TCP_KEEPCNT: 75} {
			if got, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, opt); err != nil || got != want {
				t.Errorf("option %d = %d %v, want %d", opt, got, err, want)
			}
		}
	})
}

func TestOnlyTCPIsWatched(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if Watch(a) || Silent(a) {
		t.Error("a pipe has no keepalive")
	}
}

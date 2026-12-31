package storetest

import (
	"encoding/binary"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// PGProxy is a TCP proxy before a Postgres server: a network that is slow, that
// is counted, and that can be cut, as in a failover.
type PGProxy struct {
	// DSN is that of the server, through the proxy.
	DSN string

	server string
	rtt    atomic.Int64
	trips  atomic.Int64
	down   atomic.Bool

	mu    sync.Mutex
	conns map[net.Conn]bool // both ends of each connection
}

// NewPGProxy returns a proxy before the server of dsn, a postgres:// URL. It
// ends with the test.
func NewPGProxy(t testing.TB, dsn string) *PGProxy {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("not a postgres:// URL")
	}
	server := u.Host
	if u.Port() == "" {
		server = net.JoinHostPort(u.Hostname(), "5432")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u.Host = ln.Addr().String()
	p := &PGProxy{DSN: u.String(), server: server, conns: map[net.Conn]bool{}}
	t.Cleanup(func() {
		ln.Close()
		p.Down()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

// SetRTT makes a round trip to the server take d longer.
func (p *PGProxy) SetRTT(d time.Duration) { p.rtt.Store(int64(d)) }

// Trips counts the round trips so far: a client waits for the server after each
// Sync and each simple Query.
func (p *PGProxy) Trips() int64 { return p.trips.Load() }

// Cut ends every connection there is. New ones work.
func (p *PGProxy) Cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		c.Close()
	}
}

// Down is Cut, and refuses new connections until Up.
func (p *PGProxy) Down() {
	p.down.Store(true)
	p.Cut()
}

func (p *PGProxy) Up() { p.down.Store(false) }

func (p *PGProxy) serve(client net.Conn) {
	defer client.Close()
	if p.down.Load() {
		return
	}
	server, err := net.Dial("tcp", p.server)
	if err != nil {
		return
	}
	defer server.Close()
	p.mu.Lock()
	refused := p.down.Load()
	if !refused {
		p.conns[client], p.conns[server] = true, true
	}
	p.mu.Unlock()
	if refused {
		return
	}
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.conns, client)
		delete(p.conns, server)
	}()
	var both sync.WaitGroup
	both.Add(2)
	go func() { defer both.Done(); p.pump(server, client, p.counter()) }()
	go func() { defer both.Done(); p.pump(client, server, nil) }()
	both.Wait()
}

// pump sends to dst what comes from src, half a round trip later.
func (p *PGProxy) pump(dst, src net.Conn, seen func([]byte)) {
	type part struct {
		b  []byte
		at time.Time
	}
	parts := make(chan part, 1024)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		defer dst.Close()
		failed := false
		for q := range parts {
			if failed {
				continue
			}
			time.Sleep(time.Until(q.at))
			_, err := dst.Write(q.b)
			failed = err != nil
		}
	}()
	buf := make([]byte, 64<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			b := append([]byte(nil), buf[:n]...)
			if seen != nil {
				seen(b)
			}
			parts <- part{b, time.Now().Add(time.Duration(p.rtt.Load() / 2))}
		}
		if err != nil {
			break
		}
	}
	close(parts)
	<-sent
}

// counter follows the messages of one client. The first has no type.
func (p *PGProxy) counter() func([]byte) {
	var rest []byte
	typed := 0
	return func(b []byte) {
		rest = append(rest, b...)
		for len(rest) >= typed+4 {
			size := typed + int(binary.BigEndian.Uint32(rest[typed:]))
			if len(rest) < size {
				return
			}
			if typed == 1 && (rest[0] == 'S' || rest[0] == 'Q') {
				p.trips.Add(1)
			}
			rest, typed = rest[size:], 1
		}
	}
}

package gateway

import (
	"net"
	"sync"
	"testing"
	"time"
)

// The byte that takes a tunnel tells the node how many are missing.
func TestTakeSaysHowManyTunnelsAreMissing(t *testing.T) {
	nc := newNodeConn("n1", "tok", "")
	tunnel := func() net.Conn {
		c, node := net.Pipe()
		t.Cleanup(func() { c.Close(); node.Close() })
		if !nc.park(c) {
			t.Fatal("not parked")
		}
		return node
	}
	said := func(node net.Conn) int {
		t.Helper()
		b := make([]byte, 1)
		node.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := node.Read(b); err != nil {
			t.Fatal(err)
		}
		return int(b[0])
	}
	take := func(n int) func() {
		var wg sync.WaitGroup
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := nc.take(t.Context()); err != nil {
					t.Error(err)
				}
			}()
		}
		for deadline := time.Now().Add(5 * time.Second); int(nc.waiting.Load()) < n; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("no request waits")
			}
		}
		return wg.Wait
	}

	// One request after another, as long as tunnels are parked: one each.
	first, second := tunnel(), tunnel()
	for _, node := range []net.Conn{first, second} {
		wait := take(1)
		if got := said(node); got != 1 {
			t.Errorf("a single request misses %d tunnels, want 1", got)
		}
		wait()
	}
	// Many, and none parked: every tunnel says what is left.
	const requests = 300
	wait := take(requests)
	for left := requests; left > 0; left-- {
		if got, want := said(tunnel()), min(left, 255); got != want {
			t.Fatalf("%d requests wait: the byte says %d, want %d", left, got, want)
		}
		for nc.waiting.Load() >= int32(left) {
			time.Sleep(10 * time.Microsecond)
		}
	}
	wait()
}

// Tunnels that a burst left parked are closed after a while, but never those
// that a node keeps idle.
func TestTunnelsLeftByABurstAreClosed(t *testing.T) {
	nc := newNodeConn("n1", "tok", "")
	var nodes []net.Conn
	for range 40 {
		c, node := net.Pipe()
		t.Cleanup(func() { c.Close(); node.Close() })
		nodes = append(nodes, node)
		nc.park(c)
	}
	now := time.Now()
	for _, step := range []struct {
		after time.Duration
		want  int
	}{{0, 40}, {parkedKeepFor - time.Second, 40}, {parkedKeepFor, parkedKeep}, {time.Hour, parkedKeep}} {
		nc.trim(now.Add(step.after))
		if got := len(nc.pool); got != step.want {
			t.Errorf("after %s: %d parked, want %d", step.after, got, step.want)
		}
	}
	nodes[0].SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := nodes[0].Read(make([]byte, 1)); err == nil {
		t.Error("the oldest tunnel is still open")
	}
}

package gateway

import (
	"net"
	"testing"
)

// A request goes into a parked tunnel on which the node still answers. The
// silent ones stay parked, and are used when there is nothing better.
func TestTakePrefersTunnelsThatAnswer(t *testing.T) {
	silent := map[net.Conn]bool{}
	was := tunnelSilent
	tunnelSilent = func(c net.Conn) bool { return silent[c] }
	t.Cleanup(func() { tunnelSilent = was })

	nc := newNodeConn("n1", "tok", "")
	names := map[net.Conn]string{}
	park := func(name string, isSilent bool) {
		c, node := net.Pipe()
		t.Cleanup(func() { c.Close(); node.Close() })
		go node.Read(make([]byte, 1)) // the byte that takes it
		names[c], silent[c] = name, isSilent
		if !nc.park(c) {
			t.Fatal("not parked")
		}
	}
	take := func(want string) {
		t.Helper()
		c, err := nc.take(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if names[c] != want {
			t.Errorf("took %s, want %s", names[c], want)
		}
	}
	park("silent 1", true)
	park("silent 2", true)
	park("new 1", false)
	park("silent 3", true)
	park("new 2", false)
	take("new 1")
	take("new 2")
	if got := len(nc.pool); got != 3 {
		t.Fatalf("%d silent tunnels left, want 3", got)
	}
	for c := range silent { // the network is back, or nothing else came
		silent[c] = true
	}
	for range 3 {
		if _, err := nc.take(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(nc.pool); got != 0 {
		t.Errorf("%d tunnels left", got)
	}
}

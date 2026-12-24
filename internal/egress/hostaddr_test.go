package egress

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// The node listens on its own addresses too (the gateway, SSH, the services
// of the other containers), whether they are private or public.
func TestRefuseHostRefusesTheNodesOwnAddresses(t *testing.T) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var own net.IP
	for _, a := range addrs {
		if ip := a.(*net.IPNet).IP; ip.To4() != nil && !isHost(ip) {
			own = ip
			break
		}
	}
	if own == nil {
		t.Skip("this machine has only loopback addresses")
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(own.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	up := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}}
	up.Start()
	defer up.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"*"}, BlockPrivate: allowPrivate})
	get := func(host string) (int, string) {
		t.Helper()
		resp, err := proxyClient(t, p).Get("http://" + net.JoinHostPort(host, port))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	if code, body := get(own.String()); code != 200 {
		t.Fatalf("without RefuseHost: %d %s", code, body)
	}
	p.Close() // the idle connection, which would be used again
	p.RefuseHost = true
	for _, host := range []string{own.String(), "::ffff:" + own.String()} {
		if code, body := get(host); code != 403 || !strings.Contains(body, "the node itself") {
			t.Errorf("%s: %d %s, want 403", host, code, body)
		}
	}
}

// A public address, one added while the proxy runs, and the spellings of it.
func TestRefuseHostReadsTheAddressesOnEveryDial(t *testing.T) {
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"*"}, BlockPrivate: allowPrivate})
	p.RefuseHost = true
	var addrs []net.Addr
	var failed error
	p.interfaceAddrs = func() ([]net.Addr, error) { return addrs, failed }
	check := func(ip string) error { pol := p.Policy(); return p.checkIP(&pol, net.ParseIP(ip)) }

	if err := check("203.0.113.7"); err != nil {
		t.Fatalf("before the node has the address: %v", err)
	}
	addrs = []net.Addr{
		&net.IPNet{IP: net.ParseIP("203.0.113.7"), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.ParseIP("2001:db8::7"), Mask: net.CIDRMask(64, 128)},
	}
	for _, ip := range []string{"203.0.113.7", "::ffff:203.0.113.7", "64:ff9b::203.0.113.7", "2001:db8::7"} {
		if err := check(ip); !errors.Is(err, ErrDenied) {
			t.Errorf("%s: %v, want it refused", ip, err)
		}
	}
	// Only the node's address, not its network.
	for _, ip := range []string{"203.0.113.8", "2001:db8::8"} {
		if err := check(ip); err != nil {
			t.Errorf("%s: %v", ip, err)
		}
	}
	failed = errors.New("no netlink")
	if err := check("203.0.113.8"); !errors.Is(err, ErrDenied) {
		t.Errorf("addresses unknown: %v, want it refused", err)
	}
}

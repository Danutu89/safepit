package guest

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

func dnsQuery(t *testing.T, name string, typ dnsmessage.Type) []byte {
	t.Helper()
	b, err := (&dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 7, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}},
	}).Pack()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTransparentNames(t *testing.T) {
	names := newNameTable(nameCount)
	for _, tc := range []struct {
		name  string
		typ   dnsmessage.Type
		rcode dnsmessage.RCode
		want  string // the name its address leads to
	}{
		{"example.com.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "example.com"},
		{"EXAMPLE.com.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "example.com"},
		{"_x.a-b.example.com.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, "_x.a-b.example.com"},
		{"example.com.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, ""},
		{"example.com.", 65, dnsmessage.RCodeSuccess, ""},
		{"example.com.", dnsmessage.TypeMX, dnsmessage.RCodeNotImplemented, ""},
		{"db.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
		{"a.localhost.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
		{"1.0.0.127.in-addr.arpa.", dnsmessage.TypePTR, dnsmessage.RCodeNameError, ""},
		{"a b.example.com.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
		{"a\r\nx.example.com.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
		{"a:1.example.com.", dnsmessage.TypeA, dnsmessage.RCodeNameError, ""},
	} {
		var m dnsmessage.Message
		if err := m.Unpack(names.answer(dnsQuery(t, tc.name, tc.typ))); err != nil {
			t.Fatalf("%q: %v", tc.name, err)
		}
		if m.ID != 7 || !m.Response || m.RCode != tc.rcode || len(m.Questions) != 1 {
			t.Errorf("%q %v: answer %+v", tc.name, tc.typ, m.Header)
		}
		if tc.want == "" {
			if len(m.Answers) != 0 {
				t.Errorf("%q %v: got answers %v", tc.name, tc.typ, m.Answers)
			}
			continue
		}
		if len(m.Answers) != 1 {
			t.Fatalf("%q: %d answers", tc.name, len(m.Answers))
		}
		ip := netip.AddrFrom4(m.Answers[0].Body.(*dnsmessage.AResource).A)
		got, err := names.target(netip.AddrPortFrom(ip, 22))
		if err != nil || got != tc.want+":22" {
			t.Errorf("%q: target %q, %v", tc.name, got, err)
		}
	}
	if names.answer([]byte("junk")) != nil {
		t.Error("junk got an answer")
	}
	response := dnsQuery(t, "example.com.", dnsmessage.TypeA)
	response[2] |= 0x80
	if names.answer(response) != nil {
		t.Error("a response got an answer")
	}
}

func TestTransparentTarget(t *testing.T) {
	names := newNameTable(nameCount)
	if got, err := names.target(netip.MustParseAddrPort("1.1.1.1:443")); err != nil || got != "1.1.1.1:443" {
		t.Errorf("an address: %q, %v", got, err)
	}
	for _, a := range []string{"198.18.0.1:53", "198.18.1.0:443", "198.18.255.255:443"} {
		if got, err := names.target(netip.MustParseAddrPort(a)); err == nil {
			t.Errorf("%s has no name, got %q", a, got)
		}
	}
}

func TestNameTableReuse(t *testing.T) {
	names := newNameTable(3)
	a, b, c := names.addr("a.x"), names.addr("b.x"), names.addr("c.x")
	if names.addr("a.x") != a {
		t.Fatal("a name's address changed")
	}
	names.name(b) // now c is the least recently used
	if d := names.addr("d.x"); d != c {
		t.Errorf("d.x got %s, want %s of c.x", d, c)
	}
	for ip, want := range map[netip.Addr]string{a: "a.x", b: "b.x", c: "d.x"} {
		if got, _ := names.name(ip); got != want {
			t.Errorf("%s: %q, want %q", ip, got, want)
		}
	}
	full := newNameTable(nameCount)
	var last netip.Addr
	for i := range nameCount {
		last = full.addr(fmt.Sprintf("n%d.x", i))
	}
	if last != netip.MustParseAddr("198.18.255.255") || !namePool.Contains(full.addr("one.more")) {
		t.Errorf("the last address is %s", last)
	}
}

// connectProxy stands in for the host's egress proxy: it lets ssh.test and
// addresses through to an upstream that speaks first, then echoes.
func connectProxy(t *testing.T) (dial func(context.Context) (net.Conn, error), asked chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	asked = make(chan string, 100)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				asked <- req.Method + " " + req.Host
				if strings.HasPrefix(req.Host, "denied.") {
					io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 2\r\n\r\nno")
					return
				}
				// In one write, so that the greeting comes with the answer.
				io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\nhello\n")
				io.Copy(c, br)
			}()
		}
	}()
	return func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	}, asked
}

func TestDialConnect(t *testing.T) {
	dial, asked := connectProxy(t)
	c, err := dialConnect(t.Context(), "ssh.test:22", dial)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := <-asked; got != "CONNECT ssh.test:22" {
		t.Errorf("asked for %q", got)
	}
	io.WriteString(c, "ping")
	closeWrite(c)
	if got, err := io.ReadAll(c); err != nil || string(got) != "hello\nping" {
		t.Errorf("read %q, %v", got, err)
	}
	if c, err := dialConnect(t.Context(), "denied.test:443", dial); err == nil {
		c.Close()
		t.Error("a refused CONNECT gave a connection")
	}
}

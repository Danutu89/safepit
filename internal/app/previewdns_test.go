package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func dnsQuery(t testing.TB, name string, typ dnsmessage.Type) []byte {
	t.Helper()
	m := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 7, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}},
	}
	b, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPreviewDNSAnswers(t *testing.T) {
	v4 := &previewDNS{addr: netip.MustParseAddrPort("100.64.0.7:53"), domain: "box.internal"}
	v6 := &previewDNS{addr: netip.MustParseAddrPort("[fd7a:115c:a1e0::7]:53"), domain: "box.internal"}
	const a, aaaa = dnsmessage.TypeA, dnsmessage.TypeAAAA
	for _, c := range []struct {
		d     *previewDNS
		name  string
		typ   dnsmessage.Type
		rcode dnsmessage.RCode
		ip    string
	}{
		{v4, "3000-abc.safepit.box.internal.", a, dnsmessage.RCodeSuccess, "100.64.0.7"},
		// Resolvers mix the case and expect the question back as it was.
		{v4, "3000-aBc.SafePit.box.INTERNAL.", a, dnsmessage.RCodeSuccess, "100.64.0.7"},
		// Not NXDOMAIN: the name exists, with another type.
		{v4, "3000-abc.safepit.box.internal.", aaaa, dnsmessage.RCodeSuccess, ""},
		{v4, "3000-abc.safepit.box.internal.", dnsmessage.TypeTXT, dnsmessage.RCodeSuccess, ""},
		{v6, "3000-abc.safepit.box.internal.", aaaa, dnsmessage.RCodeSuccess, "fd7a:115c:a1e0::7"},
		{v6, "3000-abc.safepit.box.internal.", a, dnsmessage.RCodeSuccess, ""},
		{v4, "safepit.box.internal.", a, dnsmessage.RCodeSuccess, ""},
		{v4, "www.safepit.box.internal.", a, dnsmessage.RCodeNameError, ""},
		{v4, "x.3000-abc.safepit.box.internal.", a, dnsmessage.RCodeNameError, ""},
		{v4, "99999-abc.safepit.box.internal.", a, dnsmessage.RCodeNameError, ""},
		{v4, "box.internal.", a, dnsmessage.RCodeRefused, ""},
		{v4, "3000-abc.notsafepit.box.internal.", a, dnsmessage.RCodeRefused, ""},
		{v4, "example.com.", a, dnsmessage.RCodeRefused, ""},
		{v4, ".", a, dnsmessage.RCodeRefused, ""},
	} {
		var m dnsmessage.Message
		if err := m.Unpack(c.d.answer(dnsQuery(t, c.name, c.typ))); err != nil {
			t.Fatalf("%s %v: %v", c.name, c.typ, err)
		}
		ip := ""
		if len(m.Answers) == 1 {
			switch r := m.Answers[0].Body.(type) {
			case *dnsmessage.AResource:
				ip = netip.AddrFrom4(r.A).String()
			case *dnsmessage.AAAAResource:
				ip = netip.AddrFrom16(r.AAAA).String()
			}
		}
		if m.RCode != c.rcode || ip != c.ip || (c.ip == "") != (len(m.Answers) == 0) {
			t.Errorf("%s %v: got %v %q (%d answers), want %v %q", c.name, c.typ, m.RCode, ip, len(m.Answers), c.rcode, c.ip)
		}
		if m.ID != 7 || !m.Response || len(m.Questions) != 1 || m.Questions[0].Name.String() != c.name {
			t.Errorf("%s: the response does not match the query: %+v", c.name, m.Header)
		}
	}
}

func TestPreviewDNSOddMessages(t *testing.T) {
	d := &previewDNS{addr: netip.MustParseAddrPort("100.64.0.7:53"), domain: "box.internal"}
	good := dnsQuery(t, "3000-abc.safepit.box.internal.", dnsmessage.TypeA)
	q := dnsmessage.Question{Name: dnsmessage.MustNewName("3000-abc.safepit.box.internal."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	pack := func(m dnsmessage.Message) []byte {
		b, err := m.Pack()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	chaos := q
	chaos.Class = dnsmessage.ClassCHAOS
	for name, c := range map[string]struct {
		msg   []byte
		rcode int // -1: no response
	}{
		"empty":         {nil, -1},
		"short":         {good[:11], -1},
		"a response":    {pack(dnsmessage.Message{Header: dnsmessage.Header{Response: true}, Questions: []dnsmessage.Question{q}}), -1},
		"cut":           {good[:20], int(dnsmessage.RCodeFormatError)},
		"no question":   {pack(dnsmessage.Message{}), int(dnsmessage.RCodeFormatError)},
		"two questions": {pack(dnsmessage.Message{Questions: []dnsmessage.Question{q, q}}), int(dnsmessage.RCodeFormatError)},
		"an update":     {pack(dnsmessage.Message{Header: dnsmessage.Header{OpCode: 5}, Questions: []dnsmessage.Question{q}}), int(dnsmessage.RCodeNotImplemented)},
		"another class": {pack(dnsmessage.Message{Questions: []dnsmessage.Question{chaos}}), int(dnsmessage.RCodeRefused)},
	} {
		resp := d.answer(c.msg)
		if c.rcode < 0 {
			if resp != nil {
				t.Errorf("%s: answered", name)
			}
			continue
		}
		var m dnsmessage.Message
		if err := m.Unpack(resp); err != nil {
			t.Errorf("%s: %v", name, err)
		} else if int(m.RCode) != c.rcode || len(m.Answers) != 0 {
			t.Errorf("%s: got %v with %d answers, want %v", name, m.RCode, len(m.Answers), dnsmessage.RCode(c.rcode))
		}
	}
}

func FuzzPreviewDNS(f *testing.F) {
	d := &previewDNS{addr: netip.MustParseAddrPort("100.64.0.7:53"), domain: "box.internal"}
	f.Add(dnsQuery(f, "3000-abc.safepit.box.internal.", dnsmessage.TypeA))
	f.Add(dnsQuery(f, "example.com.", dnsmessage.TypeAAAA))
	f.Fuzz(func(t *testing.T, query []byte) {
		resp := d.answer(query)
		if resp == nil {
			return
		}
		// A forged sender must not get much more than was sent for it.
		if len(resp) > len(query)+32 {
			t.Fatalf("%d bytes answered with %d", len(query), len(resp))
		}
		var m dnsmessage.Message
		if err := m.Unpack(resp); err != nil {
			t.Fatal(err)
		}
		if !m.Response || m.ID != uint16(query[0])<<8|uint16(query[1]) {
			t.Fatalf("not a response to the query: %+v", m.Header)
		}
	})
}

func TestPreviewDNSOption(t *testing.T) {
	for _, ok := range []string{"100.64.0.7:53", "127.0.0.1:5353", "192.168.1.4:53", "[fd7a:115c:a1e0::7]:53"} {
		if _, err := parsePreviewDNS(ok, "box.internal"); err != nil {
			t.Error(err)
		}
	}
	for _, bad := range []string{"", ":53", "0.0.0.0:53", "[::]:53", "203.0.113.4:53", "100.64.0.7", "100.64.0.7:0", "box:53", "[fe80::1%eth0]:53"} {
		if _, err := parsePreviewDNS(bad, "box.internal"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := parsePreviewDNS("100.64.0.7:53", "localhost"); err == nil {
		t.Error("accepted without a domain")
	}
	for _, role := range []string{"node", "all"} {
		a, err := Start(context.Background(), Config{
			Role: role, DataDir: t.TempDir(), Store: "memory", Runtime: "local", PreviewDNS: "0.0.0.0:53", Domain: "box.internal",
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err == nil {
			a.Close()
			t.Errorf("role %s started", role)
		}
	}
}

// At boot the address may appear after the server starts. The port in use
// stands for that here: the server starts, and answers once it can listen.
func TestPreviewDNSWaitsForItsAddress(t *testing.T) {
	busy, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	addr := busy.LocalAddr().String()
	a, err := Start(context.Background(), Config{
		Role: "gateway", DataDir: t.TempDir(), Store: "memory", PreviewDNS: addr, Domain: "Box.Internal.",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	busy.Close()

	conn, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	query, buf := dnsQuery(t, "3000-abc.safepit.box.internal.", dnsmessage.TypeA), make([]byte, 512)
	var m dnsmessage.Message
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no answer")
		}
		conn.Write(query)
		conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if n, err := conn.Read(buf); err == nil {
			if err := m.Unpack(buf[:n]); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if len(m.Answers) != 1 {
		t.Fatalf("got %+v", m)
	}

	// Close gives the port back.
	a.Close()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		c, err := net.ListenPacket("udp", addr)
		if err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
}

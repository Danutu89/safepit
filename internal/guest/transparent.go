package guest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Transparent egress: programs that know nothing of HTTP_PROXY reach the
// outside too, through the same host proxy and its policy.
//
// The guest has no NIC and cannot look a name up, so its DNS answers every
// name with an address of its own (nameTable). A TCP connection to such an
// address, or to any public one, ends in the agent, which asks the host proxy
// for CONNECT name:port. The host decides, as for a program that uses the proxy
// itself: nothing here grants access. transparent_linux.go steers the packets.

// transparentDNS is the nameserver of the guest's resolv.conf. Queries to any
// other address outside the sandbox are answered by the same server.
var transparentDNS = netip.MustParseAddr("198.18.0.1")

// namePool is what the DNS answers with: part of the range reserved for
// benchmarks (RFC 2544), which leads nowhere on the internet.
var namePool = netip.MustParsePrefix("198.18.0.0/16")

// notPublic are the addresses that stay inside the sandbox: its own and those of
// its containers. A private address outside it is reached by name, or through
// HTTP_PROXY, if the policy allows it.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

const (
	nameFirst = 256   // offset in namePool; the ones below are not handed out
	nameCount = 65280 // the rest of the /16
	nameTTL   = 60    // seconds

	// connectTimeout is for the host proxy's answer to CONNECT, which waits
	// for the connection to the destination.
	connectTimeout = 2 * time.Minute
)

// nameTable gives names addresses, and finds the name of an address again. An
// address is reused only after every other one was, least recently used first.
type nameTable struct {
	mu     sync.Mutex
	size   int
	byName map[string]*nameEntry
	byIdx  []*nameEntry
	// The entries in a ring around head: head.next is the most recently used.
	head nameEntry
}

type nameEntry struct {
	name       string
	idx        int
	prev, next *nameEntry
}

func newNameTable(size int) *nameTable {
	t := &nameTable{size: size, byName: map[string]*nameEntry{}}
	t.head.prev, t.head.next = &t.head, &t.head
	return t
}

func (t *nameTable) touch(e *nameEntry) {
	if e.prev != nil {
		e.prev.next, e.next.prev = e.next, e.prev
	}
	e.prev, e.next = &t.head, t.head.next
	e.prev.next, e.next.prev = e, e
}

func (t *nameTable) addr(name string) netip.Addr {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.byName[name]
	switch {
	case e != nil:
	case len(t.byIdx) < t.size:
		e = &nameEntry{name: name, idx: len(t.byIdx)}
		t.byIdx = append(t.byIdx, e)
		t.byName[name] = e
	default:
		e = t.head.prev
		delete(t.byName, e.name)
		e.name = name
		t.byName[name] = e
	}
	t.touch(e)
	n := nameFirst + e.idx
	base := namePool.Addr().As4()
	return netip.AddrFrom4([4]byte{base[0], base[1], byte(n >> 8), byte(n)})
}

func (t *nameTable) name(a netip.Addr) (string, bool) {
	if !namePool.Contains(a) {
		return "", false
	}
	b := a.As4()
	i := (int(b[2])<<8 | int(b[3])) - nameFirst
	t.mu.Lock()
	defer t.mu.Unlock()
	if i < 0 || i >= len(t.byIdx) {
		return "", false
	}
	t.touch(t.byIdx[i])
	return t.byIdx[i].name, true
}

// target is what to ask the host proxy for, given where a program connected.
func (t *nameTable) target(to netip.AddrPort) (string, error) {
	ip := to.Addr().Unmap()
	host := ip.String()
	if namePool.Contains(ip) {
		name, ok := t.name(ip)
		if !ok {
			return "", fmt.Errorf("no name has the address %s", ip)
		}
		host = name
	}
	return net.JoinHostPort(host, strconv.Itoa(int(to.Port()))), nil
}

// answer returns the response to a DNS query, nil if it deserves none. Whether
// a name exists is not known here: that shows when the host connects to it.
func (t *nameTable) answer(query []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil || h.Response {
		return nil
	}
	rh := dnsmessage.Header{
		ID: h.ID, Response: true, OpCode: h.OpCode,
		RecursionDesired: h.RecursionDesired, RecursionAvailable: true,
	}
	var q dnsmessage.Question
	var ip netip.Addr
	if h.OpCode != 0 {
		rh.RCode = dnsmessage.RCodeNotImplemented
	} else if q, err = p.Question(); err != nil {
		rh.RCode = dnsmessage.RCodeFormatError
	} else if _, err = p.Question(); err != dnsmessage.ErrSectionDone {
		q, rh.RCode = dnsmessage.Question{}, dnsmessage.RCodeFormatError
	} else {
		rh.RCode, ip = t.lookup(q)
	}

	b := dnsmessage.NewBuilder(nil, rh)
	b.EnableCompression()
	if q.Name.Length > 0 {
		if b.StartQuestions() != nil || b.Question(q) != nil {
			return nil
		}
	}
	if ip.IsValid() {
		rr := dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class, TTL: nameTTL}
		if b.StartAnswers() != nil || b.AResource(rr, dnsmessage.AResource{A: ip.As4()}) != nil {
			return nil
		}
	}
	out, err := b.Finish()
	if err != nil {
		return nil
	}
	return out
}

func (t *nameTable) lookup(q dnsmessage.Question) (dnsmessage.RCode, netip.Addr) {
	var none netip.Addr
	if q.Class != dnsmessage.ClassINET {
		return dnsmessage.RCodeRefused, none
	}
	name, ok := outsideName(q.Name.String())
	if !ok {
		return dnsmessage.RCodeNameError, none
	}
	switch q.Type {
	case dnsmessage.TypeA:
		return dnsmessage.RCodeSuccess, t.addr(name)
	case dnsmessage.TypeAAAA, 64, 65: // SVCB, HTTPS: clients go on with the A
		return dnsmessage.RCodeSuccess, none
	}
	// MX, TXT, SRV...: an empty answer would say there are none.
	return dnsmessage.RCodeNotImplemented, none
}

// outsideName normalizes a DNS name, and says whether it may be one of the
// internet: a bare word (a Compose service, a typo) is not, nor is anything
// that cannot stand in a CONNECT line.
func outsideName(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSuffix(s, "."))
	dot := strings.LastIndexByte(s, '.')
	if dot < 0 || len(s) > 253 {
		return "", false
	}
	switch s[dot+1:] {
	case "localhost", "local", "arpa", "invalid":
		return "", false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" {
			return "", false
		}
	}
	for _, c := range []byte(s) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' && c != '.' {
			return "", false
		}
	}
	return s, true
}

// newTransparentForwarder relays what is accepted on ln, whose connections have
// the address the program wanted as their local one, through the host proxy.
func newTransparentForwarder(ln net.Listener, names *nameTable, dial func(context.Context) (net.Conn, error)) *EgressForwarder {
	return newForwarder(ln, func(ctx context.Context, in net.Conn) (net.Conn, error) {
		to, err := netip.ParseAddrPort(in.LocalAddr().String())
		if err != nil {
			return nil, err
		}
		target, err := names.target(to)
		if err != nil {
			return nil, err
		}
		return dialConnect(ctx, target, dial)
	})
}

// dialConnect opens a tunnel to target through the proxy dial leads to.
func dialConnect(ctx context.Context, target string, dial func(context.Context) (net.Conn, error)) (net.Conn, error) {
	c, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	fail := func(err error) (net.Conn, error) {
		c.Close()
		return nil, err
	}
	if err := c.SetDeadline(time.Now().Add(connectTimeout)); err != nil {
		return fail(err)
	}
	if _, err := io.WriteString(c, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n"); err != nil {
		return fail(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return fail(err)
	}
	if resp.StatusCode != http.StatusOK {
		return fail(errors.New("egress proxy: " + resp.Status))
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		return fail(err)
	}
	// A server that speaks first (SSH, SMTP) may be in the buffer already.
	return &bufferedConn{Conn: c, r: br}, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *bufferedConn) CloseWrite() error {
	closeWrite(b.Conn)
	return nil
}

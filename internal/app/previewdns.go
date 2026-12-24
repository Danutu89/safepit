package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/Danutu89/safepit/internal/gateway"
)

// previewDNS answers DNS queries for the preview hosts, all with the address it
// listens on. A private network (Tailscale's split DNS) sends it the names
// under safepit.<domain>, so that previews need no public record.
//
// It is not a resolver: other names are refused, nothing is looked up. An answer
// says nothing about the sandbox, which the gateway checks. UDP only: no answer
// comes near the size that needs TCP.
type previewDNS struct {
	addr   netip.AddrPort
	domain string
	retry  time.Duration
	log    *slog.Logger
}

const (
	previewDNSRetry = 2 * time.Second
	previewDNSTTL   = 300 // seconds
)

// cgnat (RFC 6598) is where Tailscale addresses are.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// parsePreviewDNS checks --preview-dns. The address is also the answer, so it
// is one address, and a private one: nothing here belongs on the internet.
func parsePreviewDNS(addr, domain string) (netip.AddrPort, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return ap, fmt.Errorf("--preview-dns %q: want an IP address and a port, like 100.64.0.7:53", addr)
	}
	ip := ap.Addr().Unmap()
	if ip.Zone() != "" || !ip.IsPrivate() && !ip.IsLoopback() && !cgnat.Contains(ip) {
		return ap, fmt.Errorf("--preview-dns %q: want the private address on which clients reach the previews", addr)
	}
	if ap.Port() == 0 {
		return ap, fmt.Errorf("--preview-dns %q: port 0 is not usable", addr)
	}
	if domain == "" || domain == "localhost" {
		return ap, errors.New("--preview-dns needs --domain, the domain of the previews")
	}
	return netip.AddrPortFrom(ip, ap.Port()), nil
}

// run serves until ctx is done. The address may not exist yet (at boot the
// server can start before the VPN), so a failure is logged and tried again.
func (d *previewDNS) run(ctx context.Context) {
	failed := false
	for ctx.Err() == nil {
		conn, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(d.addr))
		if err == nil {
			d.log.Info("preview dns: listening", "addr", d.addr.String(), "zone", "safepit."+d.domain)
			failed = false
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			err = d.serve(conn)
			stop()
			conn.Close()
		}
		if ctx.Err() != nil {
			return
		}
		if !failed {
			failed = true
			d.log.Warn("preview dns: not listening, trying again", "addr", d.addr.String(), "err", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(d.retry):
		}
	}
}

func (d *previewDNS) serve(conn *net.UDPConn) error {
	buf := make([]byte, 1500)
	for {
		n, from, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			return err
		}
		if resp := d.answer(buf[:n]); resp != nil {
			// A lost answer is asked for again.
			conn.WriteToUDPAddrPort(resp, from)
		}
	}
}

// answer returns the response to a query, nil if it deserves none.
func (d *previewDNS) answer(query []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	// Never answer a response: two servers could keep each other busy.
	if err != nil || h.Response {
		return nil
	}
	rh := dnsmessage.Header{
		ID: h.ID, Response: true, OpCode: h.OpCode, Authoritative: true,
		RecursionDesired: h.RecursionDesired,
		// As Tailscale's own resolver: some clients drop an answer without it.
		RecursionAvailable: h.RecursionDesired,
	}
	var q dnsmessage.Question
	found := false
	if h.OpCode != 0 {
		rh.RCode = dnsmessage.RCodeNotImplemented
	} else if q, err = p.Question(); err != nil {
		rh.RCode = dnsmessage.RCodeFormatError
	} else if _, err = p.Question(); err != dnsmessage.ErrSectionDone {
		q, rh.RCode = dnsmessage.Question{}, dnsmessage.RCodeFormatError
	} else {
		rh.RCode, found = d.lookup(q)
	}
	rh.Authoritative = rh.RCode == dnsmessage.RCodeSuccess || rh.RCode == dnsmessage.RCodeNameError

	b := dnsmessage.NewBuilder(nil, rh)
	b.EnableCompression()
	if q.Name.Length > 0 {
		if b.StartQuestions() != nil || b.Question(q) != nil {
			return nil
		}
	}
	if found {
		if b.StartAnswers() != nil {
			return nil
		}
		rr := dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: previewDNSTTL}
		if ip := d.addr.Addr(); ip.Is4() {
			err = b.AResource(rr, dnsmessage.AResource{A: ip.As4()})
		} else {
			err = b.AAAAResource(rr, dnsmessage.AAAAResource{AAAA: ip.As16()})
		}
		if err != nil {
			return nil
		}
	}
	resp, err := b.Finish()
	if err != nil {
		return nil
	}
	return resp
}

// lookup returns the code for a question and whether the address answers it.
func (d *previewDNS) lookup(q dnsmessage.Question) (dnsmessage.RCode, bool) {
	name := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))
	zone := "safepit." + d.domain
	if q.Class != dnsmessage.ClassINET || name != zone && !strings.HasSuffix(name, "."+zone) {
		return dnsmessage.RCodeRefused, false
	}
	if name == zone {
		return dnsmessage.RCodeSuccess, false
	}
	if _, _, ok := gateway.ParsePreviewHost(name, d.domain); !ok {
		return dnsmessage.RCodeNameError, false
	}
	want := dnsmessage.TypeA
	if !d.addr.Addr().Is4() {
		want = dnsmessage.TypeAAAA
	}
	return dnsmessage.RCodeSuccess, q.Type == want
}

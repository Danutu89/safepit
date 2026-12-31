package egress

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The proxy remembers the destinations its allowlist refused, so that an agent
// can learn that Safepit stopped it, and which host to ask access for. Hosts
// come from the sandbox, which may be hostile: what is kept is bounded in
// number (proto.MaxBlockedHosts) and in length, in its canonical spelling.
//
// Only refusals of the allowlist are kept, and of those only the hosts that an
// access request could name (CheckAccessHost). An address refused because it is
// private, the node itself or cloud metadata is never kept: no approval would
// open it, and the list must never suggest one. Those keep their 403 and its
// X-Safepit-Egress-Reason.

// maxHostLen is the longest name DNS has.
const maxHostLen = 253

// blockedList is the record of one proxy.
type blockedList struct {
	mu sync.Mutex
	m  map[blockedKey]*proto.BlockedHost
}

type blockedKey struct {
	host string
	port int
}

func (p *Proxy) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// noteBlocked records that the allowlist refused host on port. port is what the
// sandbox sent: one that isn't a port is kept as 0.
func (p *Proxy) noteBlocked(host, port string) {
	name, err := CheckAccessHost(host)
	if err != nil || strings.HasPrefix(name, "*") {
		return
	}
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		n = 0
	}
	now := p.clock().UTC()
	b := &p.blocked
	b.mu.Lock()
	defer b.mu.Unlock()
	k := blockedKey{name, n}
	if h, ok := b.m[k]; ok {
		h.Count++
		h.LastAt = now
		return
	}
	if b.m == nil {
		b.m = map[blockedKey]*proto.BlockedHost{}
	}
	if len(b.m) >= proto.MaxBlockedHosts {
		var oldest blockedKey
		var at time.Time
		for k, h := range b.m {
			if at.IsZero() || h.LastAt.Before(at) {
				oldest, at = k, h.LastAt
			}
		}
		delete(b.m, oldest)
	}
	b.m[k] = &proto.BlockedHost{Host: name, Port: n, Count: 1, LastAt: now}
}

// Blocked returns the destinations the allowlist refused, the latest first:
// those of the last within, or all that are kept for 0.
func (p *Proxy) Blocked(within time.Duration) []proto.BlockedHost {
	since := p.clock().Add(-within)
	b := &p.blocked
	b.mu.Lock()
	out := make([]proto.BlockedHost, 0, len(b.m))
	for _, h := range b.m {
		if within <= 0 || !h.LastAt.Before(since) {
			out = append(out, *h)
		}
	}
	b.mu.Unlock()
	slices.SortFunc(out, func(a, b proto.BlockedHost) int {
		if c := b.LastAt.Compare(a.LastAt); c != 0 {
			return c
		}
		if c := strings.Compare(a.Host, b.Host); c != 0 {
			return c
		}
		return b.Port - a.Port
	})
	return out
}

// SetBlocked gives a new proxy what the one before it had recorded.
func (p *Proxy) SetBlocked(hosts []proto.BlockedHost) {
	b := &p.blocked
	b.mu.Lock()
	defer b.mu.Unlock()
	b.m = map[blockedKey]*proto.BlockedHost{}
	for _, h := range hosts[:min(len(hosts), proto.MaxBlockedHosts)] {
		b.m[blockedKey{h.Host, h.Port}] = &h
	}
}

// forgetAllowed drops what pol now lets through.
func (p *Proxy) forgetAllowed(pol *proto.EgressPolicy) {
	b := &p.blocked
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.m {
		if allows(pol, k.host) {
			delete(b.m, k)
		}
	}
}

// CheckAccessHost returns the allowlist entry an access request for entry
// would add, in its canonical spelling, or why it can't be asked for. A port
// is dropped: the allowlist has none. "*", a wildcard over a top-level domain,
// and addresses or names that lead to private networks, the node or cloud
// metadata are refused: an approval must never open those, whatever the
// sandbox's block_private says.
func CheckAccessHost(entry string) (string, error) {
	entry = strings.TrimSpace(entry)
	if h, port, err := net.SplitHostPort(entry); err == nil {
		if n, err := strconv.Atoi(port); err != nil || n <= 0 || n > 65535 {
			return "", fmt.Errorf("%q: bad port", entry)
		}
		entry = h
	}
	if entry == "*" {
		return "", errors.New(`"*" can't be asked for: name the hosts`)
	}
	if len(entry) > maxHostLen+2 {
		return "", errors.New("a host is at most 253 characters")
	}
	p, ok := parsePattern(entry)
	if !ok || p.all {
		return "", fmt.Errorf(`%q is not a host: use a name ("pypi.org"), a domain with everything under it ("*.pythonhosted.org") or a public address`, entry)
	}
	if len(p.name) > maxHostLen {
		return "", errors.New("a host is at most 253 characters")
	}
	if p.ip {
		a, _ := netip.ParseAddr(p.name)
		if IsPrivate(a) {
			return "", fmt.Errorf("%s is a private address, the node or cloud metadata: it can't be asked for", p.name)
		}
		return p.name, nil
	}
	if localName(p.name) {
		return "", fmt.Errorf("%s names a local network or the node: it can't be asked for", p.name)
	}
	if p.wild {
		if !strings.Contains(p.name, ".") {
			return "", fmt.Errorf("*.%s covers a whole top-level domain: name a domain under it", p.name)
		}
		return "*." + p.name, nil
	}
	return p.name, nil
}

// localName reports whether a canonical name only makes sense on a local
// network: one label ("metadata", "nas"), or a domain kept for those.
func localName(name string) bool {
	if !strings.Contains(name, ".") {
		return true
	}
	for _, d := range []string{"localhost", "local", "internal", "home.arpa", "lan", "intranet", "corp", "localdomain"} {
		if name == d || strings.HasSuffix(name, "."+d) {
			return true
		}
	}
	return false
}

// Covered reports whether the allowlist allow already lets through every host
// that entry, an allowlist entry, matches.
func Covered(allow []string, entry string) bool { return covered(allow, entry) }

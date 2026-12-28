package egress

import (
	"net"
	"net/netip"
)

func prefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

var (
	// hostRanges lead to the node itself, its link, or the metadata service
	// of the cloud it runs in (which hands out the node's credentials).
	hostRanges = prefixes(
		"0.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "224.0.0.0/4", "255.255.255.255/32",
		"::/127", "fe80::/10", "ff00::/8",
		"fd00:ec2::/32",          // AWS, IPv6
		"fd20:ce::254/128",       // Google Cloud, IPv6
		"fd00:c1::a9fe:a9fe/128", // Oracle Cloud, IPv6
		"fd00:42::42/128",        // Scaleway, IPv6
		"100.100.100.200/32",     // Alibaba Cloud
		"192.0.0.192/32",         // Oracle Cloud
		"168.63.129.16/32",       // Azure
	)
	// privateRanges are the other ones that are not the public internet.
	privateRanges = prefixes(
		"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16",
		"100.64.0.0/10", // carrier NAT, also overlay networks (Tailscale)
		"192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4",
		"fc00::/7", "fec0::/10", "64:ff9b:1::/48",
	)

	v4Compatible = netip.MustParsePrefix("::/96")
	nat64        = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour    = netip.MustParsePrefix("2002::/16")
)

// destination returns the address packets to a end up at: the IPv4 address
// carried by an IPv6 one that is translated or tunnelled, else a itself.
func destination(a netip.Addr) netip.Addr {
	a = a.Unmap().WithZone("")
	if !a.Is6() || a.IsLoopback() || a.IsUnspecified() {
		return a
	}
	b := a.As16()
	switch {
	case nat64.Contains(a), v4Compatible.Contains(a):
		return netip.AddrFrom4([4]byte(b[12:16]))
	case sixToFour.Contains(a):
		return netip.AddrFrom4([4]byte(b[2:6]))
	}
	return a
}

func in(ranges []netip.Prefix, a netip.Addr) bool {
	for _, p := range ranges {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// isHost reports whether ip is the node itself, its link or cloud metadata.
func isHost(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	return !ok || in(hostRanges, destination(a))
}

// hasAddr reports whether packets to ip end up at one of addrs.
func hasAddr(addrs []net.Addr, ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	a = destination(a)
	for _, addr := range addrs {
		n, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		if own, ok := netip.AddrFromSlice(n.IP); ok && own.Unmap() == a {
			return true
		}
	}
	return false
}

// IsPrivate reports whether a is not an address of the public internet.
func IsPrivate(a netip.Addr) bool {
	return !a.IsValid() || isPrivate(a.WithZone("").AsSlice())
}

// isPrivate reports whether ip is not an address of the public internet.
func isPrivate(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	return !ok || isHost(ip) || in(privateRanges, destination(a))
}

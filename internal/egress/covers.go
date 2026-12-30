package egress

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
)

// pattern is an allowlist entry as Allowed reads it.
type pattern struct {
	all  bool   // "*"
	name string // canonical
	wild bool   // name and everything under it
	ip   bool
}

func parsePattern(entry string) (pattern, bool) {
	entry = strings.TrimSpace(entry)
	if entry == "*" {
		return pattern{all: true}, true
	}
	domain, wild := strings.CutPrefix(entry, "*.")
	name, ip, ok := canonicalHost(domain)
	return pattern{name: name, wild: wild, ip: ip}, ok && !(wild && ip)
}

// covers reports whether every host q matches is matched by p.
func (p pattern) covers(q pattern) bool {
	switch {
	case p.all:
		return true
	case q.all || p.ip != q.ip:
		return false
	case p.wild:
		return q.name == p.name || strings.HasSuffix(q.name, "."+p.name)
	}
	return q.name == p.name && !q.wild
}

// Overlap reports whether some host matches both patterns, neither of which
// is "*".
func Overlap(a, b string) bool {
	p, ok := parsePattern(a)
	q, ok2 := parsePattern(b)
	return ok && ok2 && (p.covers(q) || q.covers(p))
}

func covered(ceiling []string, entry string) bool {
	q, ok := parsePattern(entry)
	return ok && slices.ContainsFunc(ceiling, func(c string) bool {
		p, ok := parsePattern(c)
		return ok && p.covers(q)
	})
}

// CheckPolicy returns an error for a host pattern the proxy would never match:
// a URL, a host with a port, a name that is not ASCII.
func CheckPolicy(p *proto.EgressPolicy) error {
	check := func(field, entry string) error {
		if _, ok := parsePattern(entry); !ok {
			return fmt.Errorf(`%s: %q is not a host: use a name ("github.com"), a domain with everything under it ("*.github.com"), an address or "*"`, field, entry)
		}
		return nil
	}
	for _, d := range p.AllowDomains {
		if err := check("allow_domains", d); err != nil {
			return err
		}
	}
	for _, d := range p.UpgradeHTTPS {
		if err := check("upgrade_https", d); err != nil {
			return err
		}
	}
	for _, c := range p.Credentials {
		if err := check("credentials", c.Domain); err != nil {
			return err
		}
	}
	return nil
}

// Covers returns nil when p lets a sandbox do nothing that ceiling does not,
// and otherwise an error that names what is outside it. Both are compared as
// written, not by what they resolve to.
func Covers(ceiling, p *proto.EgressPolicy) error {
	for _, d := range p.AllowDomains {
		if !covered(ceiling.AllowDomains, d) {
			return fmt.Errorf("allow_domains: %q is not allowed", d)
		}
	}
	if privateRank(p) > privateRank(ceiling) {
		return fmt.Errorf("block_private: private addresses are not allowed")
	}
	if len(p.Credentials) == 0 {
		return nil // the rest only matters to credentials
	}
	for _, c := range p.Credentials {
		if c.Gone { // it only refuses
			continue
		}
		if !slices.ContainsFunc(ceiling.Credentials, func(o proto.Credential) bool {
			return !o.Gone && c.Domain == o.Domain && c.Header == o.Header && c.Value == o.Value && (o.AllowHTTP || !c.AllowHTTP) && (!c.Allow || o.Allow && o.Secret == c.Secret)
		}) {
			return fmt.Errorf("credentials: %q for %q is not allowed", c.Header, c.Domain)
		}
	}
	if p.InterceptTLS && !ceiling.Intercepts() {
		return fmt.Errorf("intercept_tls is not allowed")
	}
	for _, d := range p.UpgradeHTTPS {
		if !covered(ceiling.UpgradeHTTPS, d) {
			return fmt.Errorf("upgrade_https: %q is not allowed", d)
		}
	}
	return nil
}

// privateRank orders block_private by what it lets through: true, then not
// said (what the node does by default), then false.
func privateRank(p *proto.EgressPolicy) int {
	switch {
	case p.BlockPrivate == nil:
		return 1
	case *p.BlockPrivate:
		return 0
	}
	return 2
}

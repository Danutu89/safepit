package main

import (
	"flag"
	"fmt"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
)

// allowFlags are --allow and --preset: together they are one allowlist.
type allowFlags struct{ allow, preset cliKVFlag }

func (a *allowFlags) register(fs *flag.FlagSet, what string) {
	fs.Var(&a.allow, "allow", what+`, comma-separated, repeatable ("github.com", "*.github.com" with everything under it, an address, "*" = everything; "" = nothing)`)
	fs.Var(&a.preset, "preset", "a named list of hosts, repeatable, on top of --allow: "+strings.Join(egress.PresetNames(), ", "))
}

func (a *allowFlags) given() bool { return a.allow != nil || a.preset != nil }

// domains is never nil: a list left out and an empty one, which lets nothing
// through, are not the same.
func (a *allowFlags) domains() ([]string, error) {
	out, err := hostList("--allow", a.allow)
	if err != nil {
		return nil, err
	}
	for _, name := range a.preset {
		hosts, ok := egress.Preset(name)
		if !ok {
			return nil, fmt.Errorf("--preset: there is no preset %q (want %s)", name, strings.Join(egress.PresetNames(), ", "))
		}
		out = addHosts(out, hosts)
	}
	return out, nil
}

// hostList reads the values of a flag that takes hosts.
func hostList(name string, values []string) ([]string, error) {
	out := []string{}
	for _, v := range values {
		for h := range strings.SplitSeq(v, ",") {
			if h = strings.TrimSpace(h); h != "" {
				out = addHosts(out, []string{h})
			}
		}
	}
	if err := egress.CheckPolicy(&proto.EgressPolicy{AllowDomains: out}); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// addHosts appends the hosts that list doesn't have yet.
func addHosts(list, hosts []string) []string {
	for _, h := range hosts {
		if !slices.ContainsFunc(list, func(have string) bool { return sameHost(have, h) }) {
			list = append(list, h)
		}
	}
	return list
}

// sameHost reports whether two allowlist entries match the same hosts, however
// they are written.
func sameHost(a, b string) bool {
	return a == b || allows([]string{a}, b) && allows([]string{b}, a)
}

// allows reports whether list lets through all that entry does.
func allows(list []string, entry string) bool {
	return egress.Covers(&proto.EgressPolicy{AllowDomains: list}, &proto.EgressPolicy{AllowDomains: []string{entry}}) == nil
}

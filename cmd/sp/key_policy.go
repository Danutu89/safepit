package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// keyPolicyFlags are the limits of an API key, for `sp key create` and
// `sp key set`. Only the ones on the command line count: a key without any is
// not restricted.
type keyPolicyFlags struct {
	fs            *flag.FlagSet
	allow         allowFlags
	maxConcurrent *int
	idlePause     *time.Duration
	idleDelete    *time.Duration
	maxTTL        *time.Duration
	secret        cliKVFlag
	account       cliKVFlag
}

func (f *keyPolicyFlags) register(fs *flag.FlagSet) {
	f.fs = fs
	f.allow.register(fs, "the hosts its sandboxes may reach at most, and do by default")
	f.maxConcurrent = fs.Int("max-concurrent", 0, "live sandboxes it may have at once, paused and hibernated ones included (0 = no limit)")
	f.idlePause = fs.Duration("idle-pause", 0, "pause its sandboxes after this long idle (0 = as the node does)")
	f.idleDelete = fs.Duration("idle-delete", 0, "delete its sandboxes for good after this long idle (0 = never)")
	f.maxTTL = fs.Duration("max-ttl", 0, "longest lifetime of its sandboxes, and the one they get by default (0 = no limit)")
	fs.Var(&f.secret, "secret", "the names of the secrets its sandboxes may use, and do by default, comma-separated, repeatable (see sp secret; \"\" = none)")
	fs.Var(&f.account, "agent-account", "the agent accounts its sandboxes may use, as AGENT=NAME, comma-separated, repeatable (see docs/ADMIN-API.md; \"\" = none)")
}

// secrets returns the names in --secret.
func (f *keyPolicyFlags) secrets() []string { return namesIn(f.secret) }

func namesIn(flag cliKVFlag) []string {
	var out []string
	for _, v := range flag {
		for name := range strings.SplitSeq(v, ",") {
			if name = strings.TrimSpace(name); name != "" && !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}

// set returns the names of the policy flags on the command line.
func (f *keyPolicyFlags) set() []string {
	var out []string
	f.fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "allow", "preset", "max-concurrent", "idle-pause", "idle-delete", "max-ttl", "secret", "agent-account":
			out = append(out, fl.Name)
		}
	})
	return out
}

// apply changes in p what the command line says and leaves the rest.
func (f *keyPolicyFlags) apply(p *proto.KeyPolicy) error {
	for _, name := range f.set() {
		var err error
		switch name {
		case "max-concurrent":
			if *f.maxConcurrent < 0 {
				err = errors.New("--max-concurrent must not be negative")
			}
			p.MaxConcurrent = *f.maxConcurrent
		case "idle-pause":
			p.IdlePauseSec, err = wholeSeconds(name, *f.idlePause)
		case "idle-delete":
			p.IdleDeleteSec, err = wholeSeconds(name, *f.idleDelete)
		case "max-ttl":
			p.MaxTTLSec, err = wholeSeconds(name, *f.maxTTL)
		case "secret":
			p.Secrets = f.secrets()
		case "agent-account":
			p.AgentAccounts = namesIn(f.account)
		}
		if err != nil {
			return err
		}
	}
	if f.allow.given() {
		hosts, err := f.allow.domains()
		if err != nil {
			return err
		}
		e := proto.EgressPolicy{}
		if p.Egress != nil {
			e = *p.Egress
		}
		e.AllowDomains = hosts
		p.Egress = &e
	}
	return nil
}

// wholeSeconds refuses what would be cut to another limit than the one asked
// for: 500ms would become 0, which is none.
func wholeSeconds(name string, d time.Duration) (int, error) {
	if d < 0 {
		return 0, fmt.Errorf("--%s must not be negative", name)
	}
	if d%time.Second != 0 {
		return 0, fmt.Errorf("--%s must be in whole seconds", name)
	}
	return int(d / time.Second), nil
}

// policyText is p in the words of the flags that set it.
func policyText(p *proto.KeyPolicy) string {
	if p == nil {
		return "none"
	}
	out := "allow=server-default"
	if p.Egress != nil {
		out = "allow=nothing"
		if len(p.Egress.AllowDomains) > 0 {
			out = "allow=" + strings.Join(p.Egress.AllowDomains, ",")
		}
	}
	if p.MaxConcurrent > 0 {
		out += fmt.Sprintf(" max-concurrent=%d", p.MaxConcurrent)
	}
	for _, l := range []struct {
		name string
		sec  int
	}{{"idle-pause", p.IdlePauseSec}, {"idle-delete", p.IdleDeleteSec}, {"max-ttl", p.MaxTTLSec}} {
		if l.sec > 0 {
			out += " " + l.name + "=" + shortDuration(time.Duration(l.sec)*time.Second)
		}
	}
	if len(p.Secrets) > 0 {
		out += " secret=" + strings.Join(p.Secrets, ",")
	}
	if len(p.AgentAccounts) > 0 {
		out += " agent-account=" + strings.Join(p.AgentAccounts, ",")
	}
	return sanitizeCell(out)
}

// storedPolicyText is policyText for `sp key ls`.
func storedPolicyText(stored string) string {
	p, err := gateway.ParseKeyPolicy(stored)
	if err != nil {
		return "unreadable" // the server refuses every request of such a key
	}
	return policyText(p)
}

// shortDuration is d.String() without its zeros: 1h, not 1h0m0s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func cmdKeySet(args []string) error {
	fs := flag.NewFlagSet("key set", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "state directory")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db)")
	var limits keyPolicyFlags
	limits.register(fs)
	allowDefault := fs.Bool("allow-default", false, "follow the server's --egress-allow again, instead of a list of its own")
	noPolicy := fs.Bool("no-policy", false, "remove all the limits: the key can then do anything with every sandbox of its owner")
	id, err := parseOneArg(fs, args)
	if err != nil {
		return err
	}
	given := len(limits.set()) > 0
	if id == "" || !given && !*allowDefault && !*noPolicy {
		return errors.New("usage: sp key set <id> [--allow HOSTS] [--preset NAME] [--allow-default] [--max-concurrent N] [--idle-pause D] [--idle-delete D] [--max-ttl D] [--secret NAMES] | --no-policy [--data-dir …] [--store …]")
	}
	if *noPolicy && (given || *allowDefault) {
		return errors.New("key set: --no-policy removes every limit: it can't be used with one")
	}
	if *allowDefault && limits.allow.given() {
		return errors.New("key set: use either --allow-default or --allow and --preset")
	}
	if err := limits.apply(&proto.KeyPolicy{}); err != nil { // before the store is opened, which may create it
		return fmt.Errorf("key set: %w", err)
	}
	st, err := openKeyStore(*dataDir, *dsn, true)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	k, err := st.GetAPIKey(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("key set: no API key %q in this store (see `sp key ls`)", id)
	} else if err != nil {
		return err
	}
	if k.RevokedAt != nil {
		return fmt.Errorf("key set: API key %q is revoked", id)
	}
	if k.SandboxID != "" {
		return fmt.Errorf("key set: %q is a token for sandbox %s only: set the limits of the API key that made it", id, k.SandboxID)
	}
	var p *proto.KeyPolicy
	if !*noPolicy {
		if p, err = gateway.ParseKeyPolicy(k.Policy); err != nil {
			return fmt.Errorf("key set: the limits of %s can't be read, so they stay as they are (%w); make another key, or drop them all with --no-policy", id, err)
		}
		if p == nil {
			p = &proto.KeyPolicy{}
		}
		if err := limits.apply(p); err != nil {
			return fmt.Errorf("key set: %w", err)
		}
		if *allowDefault {
			p.Egress = nil
		}
	}
	stored, err := gateway.EncodeKeyPolicy(p)
	if err != nil {
		return fmt.Errorf("key set: %w", err)
	}
	if err := checkSecretNames(ctx, st, k.OwnerID, limits.secrets()); err != nil {
		return fmt.Errorf("key set: --secret: %w", err)
	}
	if err := st.SetAPIKeyPolicy(ctx, id, stored); err != nil {
		return err
	}
	fmt.Fprintf(cliOut, "policy of %s: %s\n", id, policyText(p))
	if p == nil {
		fmt.Fprintf(cliErr, "warning: %s has no limits now: it can reach, change and delete every sandbox of owner %q, and give them any egress\n", id, sanitizeCell(k.OwnerID))
	}
	return nil
}

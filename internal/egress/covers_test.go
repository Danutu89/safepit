package egress

import (
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestCoversDomains(t *testing.T) {
	for _, tc := range []struct {
		ceiling, asked string // space separated
		ok             bool
	}{
		{"", "", true},
		{"github.com", "", true},
		{"", "github.com", false},
		{"", "*", false},
		{"*", "*", true},
		{"*", "github.com *.x.org 10.0.0.1 ::1", true},
		{"github.com", "github.com", true},
		{"github.com", "GitHub.com.", true},
		{"github.com", "api.github.com", false},
		{"github.com", "*.github.com", false},
		{"github.com", "github.com evil.com", false},
		{"github.com pypi.org", "pypi.org", true},
		{"*.github.com", "*", false},
		{"*.github.com", "github.com", true},
		{"*.github.com", "api.github.com", true},
		{"*.github.com", "*.github.com", true},
		{"*.github.com", "*.api.github.com", true},
		{"*.api.github.com", "*.github.com", false},
		{"*.api.github.com", "github.com", false},
		{"*.github.com", "evilgithub.com", false},
		{"*.github.com", "*.evilgithub.com", false},
		{"*.github.com", "github.com.evil.com", false},
		{"*.com", "*.github.com", true},
		{"10.0.0.1", "10.0.0.1", true},
		{"10.0.0.1", "10.0.0.2", false},
		{"2001:db8::1", "2001:0db8:0::1", true},
		{"*.0.0.1", "10.0.0.1", false}, // a name pattern never matches an address
		{"*.10.0.0.1", "10.0.0.1", false},
		// What the proxy can't match is not a way around the comparison.
		{"*", "https://github.com", false},
		{"*", "github.com:443", false},
		{"*", "*.10.0.0.1", false},
		{"*", "**", false},
		{"*", "gıthub.com", false},
		{"bad/entry", "bad/entry", false},
	} {
		c := &proto.EgressPolicy{AllowDomains: strings.Fields(tc.ceiling)}
		p := &proto.EgressPolicy{AllowDomains: strings.Fields(tc.asked)}
		if err := Covers(c, p); (err == nil) != tc.ok {
			t.Errorf("Covers(%q, %q) = %v, want ok %v", tc.ceiling, tc.asked, err, tc.ok)
		}
	}
	if Covers(&proto.EgressPolicy{AllowDomains: []string{"*"}}, &proto.EgressPolicy{AllowDomains: []string{""}}) == nil {
		t.Error("an empty entry is covered")
	}
}

func TestOverlap(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"x.org", "X.org.", true},
		{"api.x.org", "*.x.org", true},
		{"*.x.org", "*.api.x.org", true},
		{"*", "x.org", true},
		{"x.org", "y.org", false},
		{"x.org", "notx.org", false},
		{"*.a.org", "*.b.org", false},
		{"https://x.org", "*", false}, // matches nothing
	} {
		if Overlap(tc.a, tc.b) != tc.want || Overlap(tc.b, tc.a) != tc.want {
			t.Errorf("%q and %q: want %v", tc.a, tc.b, tc.want)
		}
	}
}

func TestCoversPrivate(t *testing.T) {
	yes, no := true, false
	order := []*bool{&yes, nil, &no} // from the narrowest
	for i, c := range order {
		for j, p := range order {
			err := Covers(&proto.EgressPolicy{BlockPrivate: c}, &proto.EgressPolicy{BlockPrivate: p})
			if (err == nil) != (j <= i) {
				t.Errorf("ceiling %d, asked %d: %v", i, j, err)
			}
		}
	}
}

func TestCoversCredentials(t *testing.T) {
	key := proto.Credential{Domain: "api.x.com", Header: "Authorization", Value: "v-top"}
	with := func(c proto.Credential, f func(*proto.EgressPolicy)) *proto.EgressPolicy {
		p := &proto.EgressPolicy{AllowDomains: []string{"*"}, Credentials: []proto.Credential{c}}
		if f != nil {
			f(p)
		}
		return p
	}
	edit := func(f func(*proto.Credential)) proto.Credential { c := key; f(&c); return c }
	intercept := func(p *proto.EgressPolicy) { p.InterceptTLS = true }
	upgrade := func(p *proto.EgressPolicy) { p.UpgradeHTTPS = []string{"api.x.com"} }
	plain := &proto.EgressPolicy{AllowDomains: []string{"*"}}
	for name, tc := range map[string]struct {
		ceiling, asked *proto.EgressPolicy
		ok             bool
	}{
		"same":                     {with(key, nil), with(key, nil), true},
		"none":                     {with(key, nil), plain, true},
		"new":                      {plain, with(key, nil), false},
		"other value":              {with(key, nil), with(edit(func(c *proto.Credential) { c.Value = "v-other" }), nil), false},
		"other header":             {with(key, nil), with(edit(func(c *proto.Credential) { c.Header = "X-Key" }), nil), false},
		"wider domain":             {with(key, nil), with(edit(func(c *proto.Credential) { c.Domain = "*" }), nil), false},
		"clear text":               {with(key, nil), with(edit(func(c *proto.Credential) { c.AllowHTTP = true }), nil), false},
		"no more clear text":       {with(edit(func(c *proto.Credential) { c.AllowHTTP = true }), nil), with(key, nil), true},
		"intercept":                {with(key, nil), with(key, intercept), true},
		"intercept in both":        {with(key, intercept), with(key, intercept), true},
		"upgrade":                  {with(key, nil), with(key, upgrade), false},
		"upgrade in both":          {with(key, upgrade), with(key, upgrade), true},
		"intercept with no secret": {plain, &proto.EgressPolicy{InterceptTLS: true}, true},
	} {
		err := Covers(tc.ceiling, tc.asked)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %v", name, err, tc.ok)
		}
		if err != nil && strings.Contains(err.Error(), "v-") {
			t.Errorf("%s: the error has a credential value: %v", name, err)
		}
	}
}

func TestCheckPolicy(t *testing.T) {
	if err := CheckPolicy(&proto.EgressPolicy{AllowDomains: []string{" *.x.org ", "*", "::1"}, UpgradeHTTPS: []string{"x.org"},
		Credentials: []proto.Credential{{Domain: "x.org"}}}); err != nil {
		t.Error(err)
	}
	for field, p := range map[string]*proto.EgressPolicy{
		"allow_domains": {AllowDomains: []string{"https://x.org"}},
		"upgrade_https": {UpgradeHTTPS: []string{"x.org:80"}},
		"credentials":   {Credentials: []proto.Credential{{Domain: ""}}},
	} {
		if err := CheckPolicy(p); err == nil || !strings.HasPrefix(err.Error(), field) {
			t.Errorf("%s: %v", field, err)
		}
	}
}

func TestPresets(t *testing.T) {
	for _, name := range PresetNames() {
		d, ok := Preset(name)
		if !ok || len(d) == 0 {
			t.Errorf("preset %s is empty", name)
		}
		if err := CheckPolicy(&proto.EgressPolicy{AllowDomains: d}); err != nil {
			t.Errorf("preset %s: %v", name, err)
		}
		d[0] = "changed.example"
		if again, _ := Preset(name); again[0] == d[0] {
			t.Error("a caller can change the preset")
		}
	}
	if _, ok := Preset("nope"); ok {
		t.Error("unknown preset found")
	}
}

// FuzzCovers: a policy that is covered never lets through a host its ceiling
// refuses.
func FuzzCovers(f *testing.F) {
	f.Add("*.github.com", "api.github.com", "api.github.com")
	f.Add("*", "*.x.org 10.0.0.1", "10.0.0.1")
	f.Add("*.0.0.1", "10.0.0.1", "10.0.0.1")
	f.Add("*.com", "*.github.com", "GITHUB.com.")
	f.Add("a.b", "*.a.b", "x.a.b")
	f.Fuzz(func(t *testing.T, ceiling, asked, host string) {
		c, p := strings.Split(ceiling, " "), strings.Split(asked, " ")
		if Covers(&proto.EgressPolicy{AllowDomains: c}, &proto.EgressPolicy{AllowDomains: p}) != nil {
			return
		}
		hosts := []string{host}
		for _, d := range p { // hosts the policy is about, not only random ones
			d = strings.TrimPrefix(strings.TrimSpace(d), "*.")
			hosts = append(hosts, d, "sub."+d, host+"."+d)
		}
		for _, h := range hosts {
			if Allowed(p, h) && !Allowed(c, h) {
				t.Fatalf("%q covers %q, but only the second allows %q", c, p, h)
			}
		}
	})
}

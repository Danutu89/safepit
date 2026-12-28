package egress

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func blockedKeys(l []proto.BlockedHost) string {
	var b strings.Builder
	for _, h := range l {
		fmt.Fprintf(&b, "%s:%d*%d ", h.Host, h.Port, h.Count)
	}
	return strings.TrimSpace(b.String())
}

// Only what the allowlist refused is remembered: an address refused for being
// private, the node or cloud metadata is not something to ask access for.
func TestBlockedRecordsAllowlistRefusals(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}})
	var clock time.Time
	p.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	c := proxyClient(t, p)
	get := func(url string) {
		t.Helper()
		resp, err := c.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s: status %d", url, resp.StatusCode)
			}
		}
	}
	get("http://PyPI.org./simple/")            // plain: refused by the allowlist
	get("https://pypi.org/simple/")            // CONNECT: refused by the allowlist
	get("https://pypi.org/simple/x")           // the same one again
	get("http://10.1.2.3/")                    // not allowed, and private anyway
	get("http://169.254.169.254/")             // metadata
	get("http://localhost:8080/")              // a name that leads to the node
	get(up.URL)                                // allowed, refused as private when dialed
	get("http://files.pythonhosted.org:8080/") // another port
	_, denied := p.Stats()
	if denied != 8 {
		t.Fatalf("denied %d, want 8", denied)
	}
	if got, want := blockedKeys(p.Blocked(0)), "files.pythonhosted.org:8080*1 pypi.org:443*2 pypi.org:80*1"; got != want {
		t.Fatalf("blocked %q, want %q", got, want)
	}
}

func TestBlockedIsBounded(t *testing.T) {
	p := New("sb1", nil)
	var clock time.Time
	p.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	for i := range proto.MaxBlockedHosts + 10 {
		p.noteBlocked(fmt.Sprintf("h%d.example", i), "443")
	}
	l := p.Blocked(0)
	if len(l) != proto.MaxBlockedHosts {
		t.Fatalf("%d kept, want %d", len(l), proto.MaxBlockedHosts)
	}
	if l[0].Host != fmt.Sprintf("h%d.example", proto.MaxBlockedHosts+9) || l[len(l)-1].Host != "h10.example" {
		t.Fatalf("kept from %s to %s: the oldest should go first", l[0].Host, l[len(l)-1].Host)
	}
	// One seen again is not evicted for being old.
	p.noteBlocked("h10.example", "443")
	p.noteBlocked("new.example", "443")
	l = p.Blocked(0)
	if l[0].Host != "new.example" || l[1].Host != "h10.example" || l[1].Count != 2 || l[len(l)-1].Host != "h12.example" {
		t.Fatalf("after a repeat: %s", blockedKeys(l))
	}
	// Hosts come from the sandbox: what isn't a host name is not kept.
	for _, h := range []string{strings.Repeat("a.", 130) + "com", "a\x1bb.com", "a b.com", "", "*.example", "fe80::1%eth0"} {
		p.noteBlocked(h, "443")
	}
	p.noteBlocked("ok.example", "99999")
	p.noteBlocked("ok2.example", "x")
	l = p.Blocked(0)
	for _, h := range l {
		if len(h.Host) > 253 || strings.ContainsAny(h.Host, "\x1b *%") {
			t.Fatalf("kept %q", h.Host)
		}
	}
	if l[0].Host != "ok2.example" || l[0].Port != 0 || l[1].Host != "ok.example" || l[1].Port != 0 {
		t.Fatalf("a bad port: %s", blockedKeys(l[:2]))
	}
}

func TestBlockedWithin(t *testing.T) {
	p := New("sb1", nil)
	clock := time.Unix(1000, 0)
	p.now = func() time.Time { return clock }
	p.noteBlocked("old.example", "443")
	clock = clock.Add(10 * time.Second)
	p.noteBlocked("new.example", "443")
	clock = clock.Add(time.Second)
	if got := blockedKeys(p.Blocked(5 * time.Second)); got != "new.example:443*1" {
		t.Fatalf("within 5s: %q", got)
	}
	if got := blockedKeys(p.Blocked(time.Minute)); got != "new.example:443*1 old.example:443*1" {
		t.Fatalf("within a minute: %q", got)
	}
}

// What a new policy allows is no longer blocked.
func TestBlockedForgetsWhatIsAllowed(t *testing.T) {
	p := New("sb1", nil)
	p.noteBlocked("pypi.org", "443")
	p.noteBlocked("api.pypi.org", "443")
	p.noteBlocked("example.com", "80")
	p.SetPolicy(proto.EgressPolicy{AllowDomains: []string{"*.pypi.org"}})
	if got := blockedKeys(p.Blocked(0)); got != "example.com:80*1" {
		t.Fatalf("blocked %q", got)
	}
}

func TestBlockedConcurrently(t *testing.T) {
	p := New("sb1", nil)
	done := make(chan struct{})
	for g := range 4 {
		go func() {
			defer func() { done <- struct{}{} }()
			for i := range 200 {
				p.noteBlocked(fmt.Sprintf("h%d-%d.example", g, i%60), "443")
				p.Blocked(time.Second)
			}
		}()
	}
	for range 4 {
		<-done
	}
	if n := len(p.Blocked(0)); n != proto.MaxBlockedHosts {
		t.Fatalf("%d kept", n)
	}
}

func TestCheckAccessHost(t *testing.T) {
	for in, want := range map[string]string{
		"pypi.org":              "pypi.org",
		" PyPI.org. ":           "pypi.org",
		"pypi.org:443":          "pypi.org",
		"*.pythonhosted.org":    "*.pythonhosted.org",
		"8.8.8.8":               "8.8.8.8",
		"[2001:4860::8888]:443": "2001:4860::8888",
	} {
		got, err := CheckAccessHost(in)
		if err != nil || got != want {
			t.Errorf("CheckAccessHost(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"*", "", "*.com", "*.8.8.8.8", "https://pypi.org/", "pypi.org/simple",
		"10.0.0.1", "192.168.1.1", "127.0.0.1", "::1", "169.254.169.254", "fd00:ec2::254", "100.100.100.200",
		"localhost", "LOCALHOST.", "x.localhost", "metadata", "metadata.google.internal", "printer.local", "nas.home.arpa",
		"a\x1bb.com", strings.Repeat("a.", 130) + "com", "pypi.org:0", "pypi.org:x",
	} {
		if got, err := CheckAccessHost(in); err == nil {
			t.Errorf("CheckAccessHost(%q) = %q, want an error", in, got)
		}
	}
}

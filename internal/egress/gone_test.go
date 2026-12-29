package egress

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// Where a deleted secret went, nothing goes: not without it, and not with
// another credential.
func TestGoneCredentialRefusesItsHost(t *testing.T) {
	calls := 0
	up := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer up.Close()
	_, c, _ := injecting(t, up,
		proto.Credential{Domain: "127.0.0.1", Header: "Authorization", Value: "deleted", Gone: true},
		proto.Credential{Domain: "127.0.0.1", Header: "X-Org", Value: "org"})
	resp, err := c.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "was deleted") || calls != 0 {
		t.Errorf("%d %s, %d calls", resp.StatusCode, b, calls)
	}

	_, c, _ = injecting(t, up,
		proto.Credential{Domain: "other.test", Header: "Authorization", Value: "deleted", Gone: true},
		proto.Credential{Domain: "127.0.0.1", Header: "X-Org", Value: "org"})
	if resp, err = c.Get(up.URL); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if calls != 1 {
		t.Errorf("another host was refused, too: %d", resp.StatusCode)
	}
}

func TestCoversGone(t *testing.T) {
	gone := proto.Credential{Domain: "x.org", Header: "H", Value: "deleted", Gone: true}
	set := gone
	set.Gone = false
	with := func(c ...proto.Credential) *proto.EgressPolicy {
		return &proto.EgressPolicy{Credentials: c, InterceptTLS: true}
	}
	if err := Covers(with(set), with(gone)); err != nil {
		t.Errorf("a policy that only refuses: %v", err)
	}
	if Covers(with(gone), with(set)) == nil {
		t.Error("a credential is allowed by one that is gone")
	}
}

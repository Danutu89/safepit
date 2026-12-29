package egress

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// A credential can open its host, also after a change of the policy, and only
// that one.
func TestCredentialThatOpensItsHost(t *testing.T) {
	var got string
	up := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	defer up.Close()
	cred := bearer(canary)
	p, c, _ := injecting(t, up, cred)
	set := func(allow bool) {
		cred.Allow = allow
		p.SetPolicy(proto.EgressPolicy{BlockPrivate: allowPrivate, Credentials: []proto.Credential{cred}})
	}
	get := func() error {
		got = ""
		resp, err := c.Get(up.URL)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	set(false)
	if err := get(); err == nil {
		t.Error("a credential alone opened its host")
	}
	set(true)
	if err := get(); err != nil || got != "Bearer "+canary {
		t.Errorf("%v, the server got %q", err, got)
	}
	if len(p.Blocked(0)) != 0 {
		t.Errorf("still in the list of blocked hosts: %v", p.Blocked(0))
	}
	if p.Check("other.test") == nil {
		t.Error("it opened another host")
	}
	set(false)
	if err := get(); err == nil {
		t.Error("open after it was closed")
	}
	without := cred
	without.Allow = false
	with := cred
	with.Allow = true
	pol := func(c proto.Credential) *proto.EgressPolicy {
		return &proto.EgressPolicy{Credentials: []proto.Credential{c}}
	}
	if Covers(pol(without), pol(with)) == nil || Covers(pol(with), pol(without)) != nil {
		t.Error("Covers doesn't tell them apart")
	}
}

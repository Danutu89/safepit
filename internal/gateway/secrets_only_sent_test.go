package gateway

import (
	"net/http"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestSecretOnlyInRequestsThatHadIt(t *testing.T) {
	s, node := policyServer(t, store.NewMemory(), nil)
	s.addAdmin()
	const body = `{"bindings":[{"domain":"api.test","header":"Authorization","format":"bearer","only_sent":true},{"domain":"api.test","header":"X-Api-Key","only_sent":true}],"value":"v-1"}`
	sec := admIn[proto.AdminSecret](s, 201, "PUT", "/admin/v1/owners/a/secrets/either", body)
	if len(sec.Bindings) != 2 || !sec.Bindings[0].OnlySent || !sec.Bindings[1].OnlySent {
		t.Fatalf("%+v", sec)
	}
	s.addKey("k", &proto.KeyPolicy{Secrets: []string{"either"}, Egress: allow("api.test")}, "")
	id := s.make("k", `{}`)
	if p := node.policy(id); p == nil || len(p.Credentials) != 2 || !p.Credentials[0].OnlySent || p.Credentials[0].Value != "Bearer v-1" || !p.Credentials[1].OnlySent {
		t.Errorf("the node got %+v", p)
	}
	// Bound anew, it goes to a copy as it is now.
	admIn[proto.AdminSecret](s, 200, "PUT", "/admin/v1/owners/a/secrets/either", `{"bindings":[{"domain":"api.test","header":"Authorization","format":"bearer"},{"domain":"api.test","header":"X-Api-Key","only_sent":true}],"value":"v-2"}`)
	if p := node.policy(s.fork("k", id).ID); p.Credentials[0].OnlySent || p.Credentials[0].Value != "Bearer v-2" || !p.Credentials[1].OnlySent {
		t.Errorf("the copy got %+v", p.Credentials)
	}
	s.want(http.StatusBadRequest, "a", "POST", "/v1/sandboxes", `{"egress":{"credentials":[{"domain":"x.test","header":"X","value":"v","only_sent":true}]}}`)
}

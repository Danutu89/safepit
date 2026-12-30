package gateway

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/cluster"
)

// A secret of another server works here as it did there, for the owner it is
// given to, and only with the cluster secret it was stored with.
func TestImportSecret(t *testing.T) {
	const from = "cluster-secret-of-the-other-server"
	st := newBadStore()
	s, node := secretServer(t, st)
	cfg := SecretConfig{Bindings: []Binding{to("api.x.org", "X-Key", "")}, Env: []string{"X_KEY"}}
	sec, err := SealSecret(from, "elsewhere", "x", cfg, "value-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportSecret(t.Context(), testClusterSecret, sec, "a"); err == nil || strings.Contains(err.Error(), "value-1") {
		t.Errorf("with the wrong cluster secret: %v", err)
	}
	moved := sec
	moved.OwnerID = "somebody"
	if _, err := s.ImportSecret(t.Context(), from, moved, "a"); err == nil {
		t.Error("a secret whose record was changed was taken")
	}
	junk := sec
	if junk.Value, err = cluster.Encrypt(derivedKey(from, secretKeyLabel), "not JSON"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportSecret(t.Context(), from, junk, "a"); err == nil {
		t.Error("something that is no secret was taken")
	}
	st.breaks("PutSecret", 1)
	if _, err := s.ImportSecret(t.Context(), from, sec, "a"); err == nil {
		t.Error("a secret that wasn't stored was reported as imported")
	}
	st.mend()
	if l, err := st.ListSecrets(t.Context(), ""); err != nil || len(l) != 0 {
		t.Fatalf("stored: %+v %v", l, err)
	}

	info, err := s.ImportSecret(t.Context(), from, sec, "a")
	if err != nil || info.Name != "x" || len(info.Bindings) != 1 || info.Bindings[0].Domain != "api.x.org" || len(info.Env) != 1 {
		t.Fatalf("%+v %v", info, err)
	}
	id := s.make("a", `{"egress":{"credentials":[{"secret":"x"}]}}`)
	if got := node.creds(id); got != "api.x.org X-Key value-1" {
		t.Errorf("the proxy injects %q", got)
	}
	s.want(http.StatusConflict, "b", "POST", "/v1/sandboxes", `{"egress":{"credentials":[{"secret":"x"}]}}`)
}

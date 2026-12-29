package egress

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// A host that takes either of two headers gets the one that the client uses,
// and never what the sandbox put in them.
func TestCredentialOnlyInRequestsThatHadIt(t *testing.T) {
	var got http.Header
	up := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer up.Close()
	either := []proto.Credential{
		{Domain: "127.0.0.1", Header: "Authorization", Value: "Bearer " + canary, OnlySent: true},
		{Domain: "127.0.0.1", Header: "X-Api-Key", Value: canary, OnlySent: true},
	}
	always := proto.Credential{Domain: "127.0.0.1", Header: "X-Org", Value: "org-of-the-owner"}
	for name, tc := range map[string]struct {
		creds      []proto.Credential
		sent       []string
		auth, key  string
		org, other string
	}{
		"the first":        {creds: either, sent: []string{"Authorization"}, auth: "Bearer " + canary},
		"the second":       {creds: either, sent: []string{"X-Api-Key"}, key: canary},
		"spelled with _":   {creds: either, sent: []string{"x_api_key"}, key: canary},
		"both":             {creds: either, sent: []string{"Authorization", "X-Api-Key"}, auth: "Bearer " + canary, key: canary},
		"neither":          {creds: either},
		"another header":   {creds: either, sent: []string{"X-Auth-Token"}},
		"with one for all": {creds: append([]proto.Credential{always}, either...), sent: []string{"X-Api-Key"}, key: canary, org: "org-of-the-owner"},
	} {
		t.Run(name, func(t *testing.T) {
			_, c, _ := injecting(t, up, tc.creds...)
			req, _ := http.NewRequest("GET", up.URL+"/v1", nil)
			for _, h := range tc.sent {
				req.Header[h] = []string{"mine"}
			}
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if got.Get("Authorization") != tc.auth || got.Get("X-Api-Key") != tc.key || got.Get("X-Org") != tc.org ||
				got.Get("X-Auth-Token") != "" || got["X_api_key"] != nil || got["x_api_key"] != nil {
				t.Errorf("the server got %v", got)
			}
		})
	}
}

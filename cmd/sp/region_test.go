package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/store"
)

// What sp key create and sp token create make on the store of a server is of
// the region of that server.
func TestKeysMadeOnAServerWithARegion(t *testing.T) {
	for _, region := range []string{"", "eu"} {
		dir := t.TempDir()
		st, err := store.OpenSQLite(filepath.Join(dir, "safepit.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := gateway.ClaimRegion(t.Context(), st, region); err != nil {
			t.Fatal(err)
		}
		st.Close()
		out, _, err := key(t, "create", "--data-dir="+dir)
		if err != nil {
			t.Fatal(err)
		}
		if k := field(t, out, "key"); gateway.RegionOf(k) != region || !strings.HasPrefix(k, "sp_") {
			t.Errorf("region %q: a key of region %q", region, gateway.RegionOf(k))
		}
		for owner, prefix := range map[string]string{"": "spj_", "alice": "spjo_"} {
			out, _, err := runCLI(t, "", func() error { return cmdToken([]string{"create", "--data-dir=" + dir, "--owner=" + owner}) })
			if err != nil {
				t.Fatal(err)
			}
			if tok := field(t, out, "token"); gateway.RegionOf(tok) != region || !strings.HasPrefix(tok, prefix) {
				t.Errorf("region %q, owner %q: a token of region %q", region, owner, gateway.RegionOf(tok))
			}
		}
	}
}

// Logging in again wouldn't help who has a good key and the wrong address.
func TestAnotherRegionInTheCLI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"this API key is of region us, and this server is region eu","code":"wrong_region","retryable":false,"region":"us"}`))
	}))
	defer srv.Close()
	c, err := cliNewClient(srv.URL, "sp_test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Me(t.Context())
	if got := cliError(srv.URL, err); got == nil || !strings.Contains(got.Error(), "of region us") || !strings.Contains(got.Error(), "address") {
		t.Errorf("%v", got)
	}
}

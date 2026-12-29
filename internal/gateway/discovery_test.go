package gateway

import (
	"encoding/json"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestDiscovery(t *testing.T) {
	for _, issuer := range []string{"", "https://app.example.com/x"} {
		s := newTestServer(t, store.NewMemory(), func(c *Config) { c.LoginURL = issuer })
		var d proto.Discovery
		if err := json.Unmarshal([]byte(s.want(200, "", "GET", "/.well-known/safepit", "")), &d); err != nil || d.Version == "" {
			t.Fatalf("%v %+v", err, d)
		}
		if issuer == "" && d.Login != nil || issuer != "" && (d.Login == nil || d.Login.Issuer != issuer) {
			t.Errorf("%+v", d.Login)
		}
	}
}

func TestCheckLoginURL(t *testing.T) {
	for _, ok := range []string{"", "https://app.example.com", "https://app.example.com/a", "http://localhost:3000", "http://127.0.0.1:3000", "http://[::1]:3000"} {
		if err := CheckLoginURL(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"app.example.com", "http://app.example.com", "https://user@app.example.com", "https://a.example?x=1", "https://a.example#x", "ftp://a.example", "https:a.example"} {
		if CheckLoginURL(bad) == nil {
			t.Errorf("%q is taken", bad)
		}
	}
}

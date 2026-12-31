package gateway

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestRegionOf(t *testing.T) {
	secret := strings.Repeat("0123456789abcdef", 3)
	for token, want := range map[string]string{
		"sp_eu_" + secret:            "eu",
		"spj_eu_" + secret:           "eu",
		"spjo_useast1_" + secret:     "useast1",
		"sp_" + secret:               "", // without a region, also those from before
		"spj_" + secret:              "",
		"spa_eu_" + secret:           "", // an admin token has none
		"spn_eu_" + secret:           "",
		"sp_eu_" + secret[1:]:        "",
		"sp_eu_" + secret + "0":      "",
		"sp_eu_" + secret + "\n":     "",
		"sp_EU_" + secret:            "",
		"sp_1u_" + secret:            "",
		"sp_e_" + secret:             "",
		"sp_thirteenchars_" + secret: "",
		"sp_eu_us_" + secret:         "",
		"sp_my_own_key":              "", // put there by hand
		"sp_live_key":                "",
		"":                           "",
	} {
		if got := RegionOf(token); got != want {
			t.Errorf("%q: region %q, want %q", token, got, want)
		}
	}
	for region, form := range map[string]string{"": `^sp_[0-9a-f]{48}$`, "eu": `^sp_eu_[0-9a-f]{48}$`} {
		key, shown := NewAPIKey(region)
		if !regexp.MustCompile(form).MatchString(key) || RegionOf(key) != region {
			t.Errorf("a key of region %q has another form", region)
		}
		// As much of the secret as always, and enough to tell two keys apart.
		if !strings.HasPrefix(key, shown) || len(key)-len(shown) != 39 {
			t.Errorf("region %q: %d characters of the key are shown", region, len(shown))
		}
	}
}

func TestCheckRegion(t *testing.T) {
	for _, ok := range []string{"", "eu", "us", "useast1", "abcdefghijkl"} {
		if err := CheckRegion(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"e", "EU", "eu-west", "eu_west", "1eu", " eu", "eu\n", "abcdefghijklm", "é1"} {
		if CheckRegion(bad) == nil {
			t.Errorf("%q is taken", bad)
		}
	}
}

// Every place that makes a key or a join token puts the region in it, and all
// of them open what they opened before.
func TestTokensOfARegion(t *testing.T) {
	for _, region := range []string{"", "eu"} {
		t.Run("region "+region, func(t *testing.T) {
			s, _ := policyServer(t, store.NewMemory(), func(c *Config) { c.Region = region })
			s.addAdmin()
			id := s.make("a", `{}`)
			s.keys["admin made"] = admIn[proto.NewKey](s, 201, "POST", "/admin/v1/owners/a/keys", `{"name":"ci"}`).Key
			for _, name := range []string{"a", "admin made"} {
				if got := RegionOf(s.keys[name]); got != region || !strings.HasPrefix(s.keys[name], "sp_") {
					t.Errorf("%s: the key is of region %q", name, got)
				}
				body := s.want(200, name, "GET", "/v1/me", "")
				if me := decode[proto.Me](t, body); me.Region != region || strings.Contains(body, `"region"`) != (region != "") {
					t.Errorf("%s: %s", name, body)
				}
			}
			bound := s.mint("bound", "a", id)
			if got := RegionOf(bound.Token); got != region {
				t.Errorf("the token of a sandbox is of region %q", got)
			}
			s.want(200, "bound", "POST", "/mcp/"+id, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
			info := s.adm("GET", "/admin/v1", "").Body.String()
			if decode[proto.AdminInfo](t, info).Region != region || strings.Contains(info, `"region"`) != (region != "") {
				t.Errorf("%s", info)
			}
			for path, prefix := range map[string]string{"/admin/v1/join-tokens": "spj_", "/admin/v1/owners/a/join-tokens": "spjo_"} {
				tok := admIn[proto.NewJoinToken](s, 201, "POST", path, "").Token
				if RegionOf(tok) != region || !strings.HasPrefix(tok, prefix) {
					t.Errorf("%s: a token of region %q", path, RegionOf(tok))
				}
				if rec := s.nodeCall("POST", "register", tok, `{"id":"`+prefix+`","runtime":"local"}`, ""); rec.Code != 200 {
					t.Errorf("%s: its token joins nothing: %d %s", path, rec.Code, rec.Body)
				}
			}
			// Keys and tokens from before the flag.
			old, _ := NewAPIKey("")
			for name, key := range map[string]string{"old": old, "by hand": "sp_us_by_hand"} {
				if err := s.cfg.Store.CreateAPIKey(t.Context(), store.APIKey{ID: name, OwnerID: "a", Hash: store.HashKey(key), Prefix: "sp_"}); err != nil {
					t.Fatal(err)
				}
				s.keys[name] = key
				s.want(200, name, "GET", "/v1/me", "")
			}
		})
	}
}

// What is of another region says so. What is of this one, or of none, and isn't
// known gets the answer that it always got.
func TestAnotherRegion(t *testing.T) {
	const eu, invalid = "this API key is of region us, and this server is region eu", "invalid API key"
	for _, c := range []struct{ server, key, code, msg, region string }{
		{"eu", "us", proto.CodeWrongRegion, eu, "us"},
		{"eu", "eu", "unauthorized", invalid, ""},
		{"eu", "", "unauthorized", invalid, ""},
		{"", "us", "unauthorized", invalid, ""},
		{"", "", "unauthorized", invalid, ""},
	} {
		s, _ := policyServer(t, store.NewMemory(), func(cfg *Config) { cfg.Region, cfg.JoinToken = c.server, "join" })
		s.keys["other"], _ = NewAPIKey(c.key)
		for _, call := range []string{"GET /v1/sandboxes", "GET /v1/me", "POST /mcp", "POST /mcp/sb1", "GET /v1/sandboxes/sb1/pty"} {
			method, path, _ := strings.Cut(call, " ")
			rec := s.call(t.Context(), "other", method, path, "")
			body := rec.Body.String()
			e := decode[apiErrorBody](t, body)
			if rec.Code != http.StatusUnauthorized || e.Code != c.code || e.Error != c.msg || e.Region != c.region || e.Retryable ||
				strings.Contains(body, `"region"`) != (c.region != "") {
				t.Errorf("server %q, key %q, %s: %d %s", c.server, c.key, call, rec.Code, body)
			}
			if strings.Contains(body, s.keys["other"][len(s.keys["other"])-48:]) {
				t.Errorf("%s: the answer has the key", call)
			}
			rec = s.callWith("other", method, path, "", map[string]string{proto.HeaderErrors: proto.ErrorsStructured})
			if d, ok := proto.ParseError(rec.Body.Bytes()); !ok || d.Code != c.code || d.Message != c.msg || d.Region != c.region {
				t.Errorf("structured, server %q, key %q, %s: %s", c.server, c.key, call, rec.Body)
			}
		}
		for _, prefix := range []string{JoinTokenPrefix, store.OwnJoinTokenPrefix} {
			rec := s.nodeCall("POST", "register", NewToken(prefix, c.key), `{"id":"n9","runtime":"local"}`, "")
			e := decode[apiErrorBody](t, rec.Body.String())
			want := "bad join token"
			if c.region != "" {
				want = "this join token is of region us, and this server is region eu"
			}
			if rec.Code != http.StatusUnauthorized || e.Code != c.code || e.Error != want || e.Region != c.region {
				t.Errorf("server %q, %s of %q: %d %s", c.server, prefix, c.key, rec.Code, rec.Body)
			}
		}
	}
}

func TestClaimRegion(t *testing.T) {
	st := store.NewMemory()
	claim := func(region, refusal string) {
		t.Helper()
		err := ClaimRegion(t.Context(), st, region)
		if (err != nil) != (refusal != "") || err != nil && !strings.Contains(err.Error(), refusal) {
			t.Errorf("a server of region %q: %v, want %q", region, err, refusal)
		}
	}
	stored := func(want string) {
		t.Helper()
		if got, err := StoredRegion(t.Context(), st); err != nil || got != want {
			t.Errorf("the database is of region %q (%v), want %q", got, err, want)
		}
	}
	claim("", "")
	stored("")
	if _, err := st.GetSetting(t.Context(), regionSetting); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a server without a region writes one: %v", err)
	}
	claim("eu", "")
	claim("eu", "")
	claim("us", "this database is of region eu")
	claim("", "--region=eu")
	stored("eu")
}

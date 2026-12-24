package e2e

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A key revoked in the store (`sp key revoke`) stops working at the next
// request on every replica: REST, MCP and the preview links it gave out. The
// owner's other keys, and their links, keep working.
func TestRevokedKeyStopsEverywhere(t *testing.T) {
	h := startHA(t, haOpts{})
	other, err := h.a.Gateway.CreateAPIKey(h.ctx, "o1", "other")
	if err != nil {
		t.Fatal(err)
	}
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "app") }))
	defer dev.Close()
	port, _ := strconv.Atoi(dev.URL[strings.LastIndex(dev.URL, ":")+1:])

	var sb proto.Sandbox
	if code := h.apiA.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{PreviewAuth: "token"}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	hc := &http.Client{
		Transport:     &http.Transport{Proxy: nil},
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer hc.CloseIdleConnections()
	send := func(req *http.Request) *http.Response {
		t.Helper()
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp
	}
	preview := func(base, query string, ck *http.Cookie) *http.Response {
		t.Helper()
		req, err := http.NewRequest("GET", base+"/?"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = strconv.Itoa(port) + "-" + sb.ID + ".safepit.safepit-test.local"
		if ck != nil {
			req.AddCookie(ck)
		}
		return send(req)
	}
	mcp := func(base, key string) int {
		t.Helper()
		req, err := http.NewRequest("POST", base+"/mcp/"+sb.ID, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		return send(req).StatusCode
	}
	// link is a preview URL's query and the cookie it turns into.
	type link struct {
		query  string
		cookie *http.Cookie
	}
	open := func(key string) link {
		t.Helper()
		c := *h.apiB
		c.key = key
		var got struct{ URL string }
		if code := c.do("GET", "/v1/sandboxes/"+sb.ID+"/preview/"+strconv.Itoa(port), nil, &got); code != http.StatusOK {
			t.Fatalf("preview url: %d", code)
		}
		u, err := url.Parse(got.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp := preview(h.apiA.base, u.RawQuery, nil)
		if resp.StatusCode != http.StatusFound || len(resp.Cookies()) != 1 {
			t.Fatalf("open the preview link: %d", resp.StatusCode)
		}
		return link{u.RawQuery, resp.Cookies()[0]}
	}
	revoked, kept := open(h.key), open(other)

	check := func(when, key string, l link, call, opened, visit int) {
		t.Helper()
		for name, c := range map[string]api{"A": *h.apiA, "B": *h.apiB} {
			c.key = key
			if code := c.do("GET", "/v1/sandboxes/"+sb.ID, nil, nil); code != call {
				t.Errorf("%s: REST on %s: %d, want %d", when, name, code, call)
			}
			if code := mcp(c.base, key); code != call {
				t.Errorf("%s: MCP on %s: %d, want %d", when, name, code, call)
			}
			if code := preview(c.base, l.query, nil).StatusCode; code != opened {
				t.Errorf("%s: preview link on %s: %d, want %d", when, name, code, opened)
			}
			if code := preview(c.base, "", l.cookie).StatusCode; code != visit {
				t.Errorf("%s: preview cookie on %s: %d, want %d", when, name, code, visit)
			}
		}
	}
	check("before", h.key, revoked, 200, 302, 200)
	k, err := h.a.Store.LookupAPIKey(h.ctx, store.HashKey(h.key))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.a.Store.RevokeAPIKey(h.ctx, k.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	check("revoked key", h.key, revoked, 401, 401, 401)
	check("the other key", other, kept, 200, 302, 200)
}

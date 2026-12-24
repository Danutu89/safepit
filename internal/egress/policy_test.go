package egress

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// allowPrivate is what a policy says to reach the test servers on 127.0.0.1.
var allowPrivate = new(bool)

var blockPrivate = func() *bool { v := true; return &v }()

func policyFromJSON(t *testing.T, s string) proto.EgressPolicy {
	t.Helper()
	var p proto.EgressPolicy
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// Private addresses are reached only by a policy that says so.
func TestPrivateAddressesNeedAnExplicitPolicy(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	get := func(p *Proxy) (int, string, http.Header) {
		t.Helper()
		resp, err := proxyClient(t, p).Get(up.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	const absent, off, on, null = `{"allow_domains":["*"]}`, `{"allow_domains":["*"],"block_private":false}`,
		`{"allow_domains":["*"],"block_private":true}`, `{"allow_domains":["*"],"block_private":null}`
	for pol, want := range map[string]int{absent: 403, null: 403, on: 403, off: 200} {
		p := policyFromJSON(t, pol)
		if got, _, _ := get(New("sb1", &p)); got != want {
			t.Errorf("%s: %d, want %d", pol, got, want)
		}
	}

	// An update replaces the policy: without the field the protection is back.
	open := policyFromJSON(t, off)
	p := New("sb1", &open)
	p.SetPolicy(policyFromJSON(t, absent))
	code, body, header := get(p)
	if code != 403 {
		t.Fatalf("after an update without block_private: %d, want 403", code)
	}
	for _, want := range []string{"private address", `"block_private": false`} {
		if !strings.Contains(body, want) {
			t.Errorf("the sandbox gets %q, want it to mention %q", body, want)
		}
	}
	// All that an HTTPS client shows of a refused CONNECT is the header.
	if got := header.Get(HeaderReason); !strings.Contains(got, "private address") {
		t.Errorf("%s = %q", HeaderReason, got)
	}

	// Who runs the node decides for the policies that don't say.
	for pol, want := range map[string]int{absent: 200, null: 200, on: 403, off: 200} {
		pol := policyFromJSON(t, pol)
		p := New("sb1", &pol)
		p.AllowPrivate = true
		if got, _, _ := get(p); got != want {
			t.Errorf("%+v on a node with AllowPrivate: %d, want %d", pol, got, want)
		}
	}
	p = New("sb1", &proto.EgressPolicy{AllowDomains: []string{"*"}})
	p.AllowPrivate, p.RefuseHost = true, true
	if got, _, _ := get(p); got != 403 {
		t.Errorf("RefuseHost with AllowPrivate: %d, want 403", got)
	}

	// What belongs to who runs the node is not the policy's to open.
	p = New("sb1", &open)
	p.RefuseHost = true
	if got, body, _ := get(p); got != 403 || strings.Contains(body, "block_private") {
		t.Errorf("RefuseHost with block_private off: %d %q, want 403 without advice that would not help", got, body)
	}
}

// A download that has begun ends with the policy that allowed it, like a
// tunnel does, whether its host or its address is no longer allowed.
func TestRequestsInFlightEndWithThePolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		pol  string
		ends bool
	}{
		"host no longer allowed":    {`{"allow_domains":["api.github.com"],"block_private":false}`, true},
		"address no longer allowed": {`{"allow_domains":["*"]}`, true},
		"another host added":        {`{"allow_domains":["api.github.com","127.0.0.1"],"block_private":false}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "a")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
				io.WriteString(w, "b")
			}))
			defer up.Close()
			p := New("sb1", &proto.EgressPolicy{AllowDomains: []string{"*"}, BlockPrivate: allowPrivate})
			resp, err := proxyClient(t, p).Get(up.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			p.SetPolicy(policyFromJSON(t, tc.pol))
			timer := time.AfterFunc(300*time.Millisecond, func() { close(release) })
			defer timer.Stop()
			rest, _ := io.ReadAll(resp.Body)
			if got := len(rest) == 0; got != tc.ends {
				t.Errorf("the rest of the answer is %q, want it cut: %v", rest, tc.ends)
			}
		})
	}
}

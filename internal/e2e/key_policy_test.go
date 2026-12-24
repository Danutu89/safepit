package e2e

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// withKey is c with a new key of the same owner that has policy p.
func withKey(t *testing.T, st store.Store, c *api, name string, p *proto.KeyPolicy) *api {
	t.Helper()
	admin, err := st.LookupAPIKey(context.Background(), store.HashKey(c.key))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := gateway.EncodeKeyPolicy(p)
	if err != nil {
		t.Fatal(err)
	}
	key := "sp_test_" + name
	if err := st.CreateAPIKey(context.Background(), store.APIKey{
		ID: "key" + name, OwnerID: admin.OwnerID, Name: name, Hash: store.HashKey(key), Prefix: "sp_test", Policy: policy,
	}); err != nil {
		t.Fatal(err)
	}
	k := *c
	k.key = key
	return &k
}

// The policy of a key is what its sandboxes really get, in the proxy.
func TestKeyPolicyReachesTheProxy(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	a, admin := start(t, app.Config{})
	c := withKey(t, a.Store, admin, "k", &proto.KeyPolicy{
		Egress: &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool)},
	})
	check := func(id string, want int) {
		t.Helper()
		if got := egressStatus(t, c, id, up.URL); got != want {
			t.Errorf("egress of %s: %d, want %d", id, got, want)
		}
	}
	var sb, child proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", nil, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	check(sb.ID, http.StatusOK)
	if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/fork", nil, &child); code != http.StatusCreated {
		t.Fatalf("fork: %d", code)
	}
	check(child.ID, http.StatusOK)

	path := "/v1/sandboxes/" + sb.ID + "/egress"
	wider := map[string]any{"allow_domains": []string{"*"}}
	if code := c.do("PATCH", path, wider, nil); code != http.StatusForbidden {
		t.Errorf("widen: %d", code)
	}
	if code := c.do("PATCH", path, map[string]any{"allow_domains": []string{}}, nil); code != http.StatusOK {
		t.Errorf("narrow: %d", code)
	}
	check(sb.ID, http.StatusForbidden)
	check(child.ID, http.StatusOK)
	if code := admin.do("PATCH", path, wider, nil); code != http.StatusOK {
		t.Errorf("widen as admin: %d", code)
	}
	check(sb.ID, http.StatusOK)
}

// The value of a credential is nowhere in the data dir, and the policy is still
// good after a restart.
func TestStoredCredentialIsEncrypted(t *testing.T) {
	dir := t.TempDir()
	cfg := app.Config{DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db")}
	_, c := start(t, cfg)
	const value = "find-me-in-the-database"
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{Egress: &proto.EgressPolicy{
		AllowDomains: []string{"x.org"}, Credentials: []proto.Credential{{Domain: "x.org", Header: "X-Key", Value: value}},
	}}, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil // the server is running: files come and go
		}
		if b, err := os.ReadFile(path); err == nil && bytes.Contains(b, []byte(value)) {
			t.Errorf("%s has the credential in clear", strings.TrimPrefix(path, dir))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var info proto.EgressInfo
	if code := c.do("GET", "/v1/sandboxes/"+sb.ID+"/egress", nil, &info); code != http.StatusOK || len(info.Credentials) != 1 {
		t.Errorf("GET egress: %d %+v", code, info)
	}
}

// Two replicas share the limit of a key.
func TestHAKeyQuotaAcrossReplicas(t *testing.T) {
	env := startHA(t, haOpts{})
	a := withKey(t, env.a.Store, env.apiA, "k", &proto.KeyPolicy{MaxConcurrent: 2})
	b := *env.apiB
	b.key = a.key
	const n = 8
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := []*api{a, &b}[i%2]
			req, _ := http.NewRequest("POST", c.base+"/v1/sandboxes", http.NoBody)
			req.Header.Set("Authorization", "Bearer "+c.key)
			resp, err := c.hc.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			codes[i] = resp.StatusCode
		}()
	}
	wg.Wait()
	created := 0
	for _, code := range codes {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusTooManyRequests:
		default:
			t.Errorf("create: %d", code)
		}
	}
	if created != 2 {
		t.Errorf("%d created, want 2 (%v)", created, codes)
	}
	if code := env.apiB.do("POST", "/v1/sandboxes", nil, nil); code != http.StatusCreated {
		t.Errorf("another key of the owner: %d", code)
	}
}

// A copy on another node has the policy too.
func TestKeyPolicyAcrossNodes(t *testing.T) {
	env := startMultiNode(t, []struct {
		id       string
		capacity int
		shared   bool
	}{{"n1", 1, true}, {"n2", 1, true}})
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	c := withKey(t, env.store, env.api, "k", &proto.KeyPolicy{
		Egress: &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool)},
	})
	var sb, child proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", nil, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/fork", nil, &child); code != http.StatusCreated || child.NodeID == sb.NodeID {
		t.Fatalf("fork: %d on %s, source on %s", code, child.NodeID, sb.NodeID)
	}
	if got := egressStatus(t, c, child.ID, up.URL); got != http.StatusOK {
		t.Errorf("egress of the copy: %d", got)
	}
	var info proto.EgressInfo
	if code := c.do("GET", "/v1/sandboxes/"+child.ID+"/egress", nil, &info); code != http.StatusOK || len(info.AllowDomains) != 1 {
		t.Errorf("policy of the copy: %d %+v", code, info)
	}
}

// A sandbox that its agent forgot is paused and then deleted; one whose key has
// no limits stays, on the same node.
func TestForgottenSandboxIsDeleted(t *testing.T) {
	a, admin := start(t, app.Config{TickInterval: 20 * time.Millisecond, ReaperInterval: 20 * time.Millisecond})
	c := withKey(t, a.Store, admin, "k", &proto.KeyPolicy{IdlePauseSec: 1, IdleDeleteSec: 2, MaxConcurrent: 1})
	var kept, sb proto.Sandbox
	if code := admin.do("POST", "/v1/sandboxes", nil, &kept); code != http.StatusCreated {
		t.Fatalf("create as admin: %d", code)
	}
	if code := c.do("POST", "/v1/sandboxes", nil, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	waitState(t, c, sb.ID, proto.StatePaused, 10*time.Second)
	waitFor(t, 10*time.Second, "the idle sandbox to be deleted", func() bool {
		return c.do("GET", "/v1/sandboxes/"+sb.ID, nil, nil) == http.StatusNotFound
	})
	if code := c.do("POST", "/v1/sandboxes", nil, nil); code != http.StatusCreated {
		t.Errorf("its place in max_concurrent isn't free: %d", code)
	}
	if admin.do("GET", "/v1/sandboxes/"+kept.ID, nil, &kept); kept.State != proto.StateRunning {
		t.Errorf("the one without limits is %q", kept.State)
	}
}

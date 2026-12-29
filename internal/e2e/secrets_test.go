package e2e

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A named secret gets to the site it is for and nowhere else: not to the
// sandbox, not in clear to the disk.
func TestNamedSecret(t *testing.T) {
	const value = "find-me-in-the-data-dir"
	got := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got <- r.Header.Get("X-Key") }))
	defer up.Close()
	dir := t.TempDir()
	a, admin := start(t, app.Config{DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db")})
	owner, err := a.Store.LookupAPIKey(context.Background(), store.HashKey(admin.key))
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := os.ReadFile(filepath.Join(dir, "cluster-secret"))
	if err != nil {
		t.Fatal(err)
	}
	sec, err := gateway.SealSecret(strings.TrimSpace(string(cluster)), owner.OwnerID, "site", gateway.SecretConfig{
		Bindings: []gateway.Binding{{Domain: "127.0.0.1", Header: "X-Key"}},
	}, value)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.PutSecret(context.Background(), sec); err != nil {
		t.Fatal(err)
	}
	open := &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool)}

	// The site of the test has no certificate, so the request allows http.
	req := proto.CreateSandboxRequest{Egress: &proto.EgressPolicy{
		AllowDomains: open.AllowDomains, BlockPrivate: open.BlockPrivate,
		Credentials: []proto.Credential{{Secret: "site", AllowHTTP: true}},
	}}
	var sb proto.Sandbox
	if code := admin.do("POST", "/v1/sandboxes", req, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	if code := egressStatus(t, admin, sb.ID, up.URL); code != http.StatusOK {
		t.Fatalf("egress: %d", code)
	}
	if h := <-got; h != value {
		t.Errorf("the site got %q", h)
	}

	// Made by an agent through /mcp it has the secret of the key, and doesn't
	// send it in clear.
	agent := withKey(t, a.Store, admin, "agent", &proto.KeyPolicy{Egress: open, Secrets: []string{"site"}})
	id := sandboxID(t, agent.ok("/mcp", "create_sandbox", map[string]any{}))
	var info proto.EgressInfo
	if code := agent.do("GET", "/v1/sandboxes/"+id+"/egress", nil, &info); code != http.StatusOK || len(info.Credentials) != 1 || !info.InterceptTLS {
		t.Errorf("GET egress: %d %+v", code, info)
	}
	if code := egressStatus(t, agent, id, up.URL); code != http.StatusForbidden {
		t.Errorf("over http: %d, want 403", code)
	}
	res, err := agent.sandbox(id).Exec(context.Background(), proto.ExecRequest{Shell: "env"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, value) {
		t.Error("the sandbox can read it")
	}

	// A new value gets to both, also to the one that sleeps, and to the site with
	// the next request.
	renew := func(value string) {
		t.Helper()
		sec, err := gateway.SealSecret(strings.TrimSpace(string(cluster)), owner.OwnerID, "site", gateway.SecretConfig{
			Bindings: []gateway.Binding{{Domain: "127.0.0.1", Header: "X-Key"}},
		}, value)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Store.PutSecret(context.Background(), sec); err != nil {
			t.Fatal(err)
		}
	}
	settled := func() bool {
		ro, err := a.Store.SecretRollout(context.Background(), owner.OwnerID, "site", 10)
		return err == nil && ro.Sandboxes == 2 && ro.Applied == 2
	}
	if code := agent.do("POST", "/v1/sandboxes/"+id+"/pause", nil, nil); code >= 300 {
		t.Fatalf("pause: %d", code)
	}
	renew(value + "-2")
	waitFor(t, 10*time.Second, "the new value in both sandboxes", settled)
	var asleep proto.Sandbox
	if code := agent.do("GET", "/v1/sandboxes/"+id, nil, &asleep); code != http.StatusOK || asleep.State != proto.StatePaused {
		t.Errorf("the one that slept: %d %s", code, asleep.State)
	}
	if code := egressStatus(t, admin, sb.ID, up.URL); code != http.StatusOK {
		t.Fatalf("egress: %d", code)
	}
	if h := <-got; h != value+"-2" {
		t.Errorf("the site got %q", h)
	}
	// Written a moment before a request, it is there for that request.
	renew(value + "-3")
	if code := egressStatus(t, admin, sb.ID, up.URL); code != http.StatusOK {
		t.Fatalf("egress: %d", code)
	}
	if h := <-got; h != value+"-3" {
		t.Errorf("the site got %q", h)
	}
	if err := a.Store.DeleteSecret(context.Background(), owner.OwnerID, "site"); err != nil {
		t.Fatal(err)
	}
	if code := egressStatus(t, admin, sb.ID, up.URL); code != http.StatusForbidden {
		t.Errorf("after the secret was deleted: %d, want 403", code)
	}

	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil // the server is running: files come and go
		}
		if b, err := os.ReadFile(path); err == nil && bytes.Contains(b, []byte(value)) {
			t.Errorf("%s has it in clear", strings.TrimPrefix(path, dir))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

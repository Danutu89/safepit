package e2e

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// From the admin API to a program in a sandbox that asks a service of the host,
// over its socket and over TCP, and to the end of it when the service goes.
func TestHostServices(t *testing.T) {
	dir := shortTemp(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	host := filepath.Join(dir, "db.sock")
	ln, err := net.Listen("unix", host)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(host, 0o666); err != nil {
		t.Fatal(err)
	}
	// It answers once the program said that there is no more to come.
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b, _ := io.ReadAll(c)
				_, _ = io.WriteString(c, "got "+string(b))
			}()
		}
	}()

	a, c := start(t, app.Config{DataDir: filepath.Join(dir, "data"), HeartbeatInterval: 50 * time.Millisecond})
	key, err := a.Store.LookupAPIKey(t.Context(), store.HashKey(c.key))
	if err != nil {
		t.Fatal(err)
	}
	token, prefix := gateway.NewAdminToken()
	if err := a.Store.CreateAdminToken(t.Context(), store.AdminToken{ID: gateway.NewAdminID(), Hash: store.HashKey(token), Prefix: prefix, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	admin := func(method, body string) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, "http://admin.local/admin/v1/host-services/db", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		a.Gateway.AdminHandler().ServeHTTP(rec, req)
		if rec.Code >= 300 {
			t.Fatalf("%s: %d %s", method, rec.Code, rec.Body)
		}
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()
	req := proto.CreateSandboxRequest{Services: []proto.SandboxService{{Name: "db", Path: "/run/db.sock", TCPPort: port}}}
	if code := c.do("POST", "/v1/sandboxes", req, nil); code != http.StatusForbidden {
		t.Fatalf("before the service: %d", code)
	}
	admin("PUT", `{"socket":"`+host+`","owners":["`+key.OwnerID+`"]}`)
	var sb proto.Sandbox
	if code := c.do("POST", "/v1/sandboxes", req, &sb); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	where, err := c.sandbox(sb.ID).Exec(t.Context(), proto.ExecRequest{Shell: "pwd"})
	if err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(strings.TrimSpace(where.Stdout), "run/db.sock")
	ask := func(network, addr string) (string, error) {
		conn, err := net.Dial(network, addr)
		if err != nil {
			return "", err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(conn, "question")
		_ = conn.(interface{ CloseWrite() error }).CloseWrite()
		b, err := io.ReadAll(conn)
		return string(b), err
	}
	works := func(when string) {
		t.Helper()
		for network, addr := range map[string]string{"unix": inside, "tcp": net.JoinHostPort("127.0.0.1", strconv.Itoa(port))} {
			if got, err := ask(network, addr); err != nil || got != "got question" {
				t.Errorf("%s, %s: %q, %v", when, network, got, err)
			}
		}
	}
	works("after the create")
	for _, what := range []string{"pause", "resume"} {
		if code := c.do("POST", "/v1/sandboxes/"+sb.ID+"/"+what, nil, nil); code >= 300 {
			t.Fatalf("%s: %d", what, code)
		}
	}
	works("after a pause")
	admin("DELETE", "")
	if got, _ := ask("unix", inside); got != "" {
		t.Errorf("after the service was deleted: %q", got)
	}
	// Written to the store beside the server, as sp host-service does, it comes
	// with a heartbeat.
	if _, _, err := gateway.PutHostService(t.Context(), a.Store, "db", proto.PutHostServiceRequest{Socket: host, Owners: []string{"*"}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "the service in the sandbox", func() bool { got, _ := ask("unix", inside); return got == "got question" })
}

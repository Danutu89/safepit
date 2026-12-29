//go:build linux

package node

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// TestRealGVisorEgress drives the whole egress path with the runsc in PATH:
// curl in the sandbox, the forwarder, the node's proxy, interception with a CA
// that only the system trust store knows, and the same after a hibernation.
// Like the runtime's real tests it needs SAFEPIT_TEST_GVISOR_TEMPLATES; the
// template also needs curl.
func TestRealGVisorEgress(t *testing.T) {
	templates := os.Getenv("SAFEPIT_TEST_GVISOR_TEMPLATES")
	if templates == "" {
		t.Skip("SAFEPIT_TEST_GVISOR_TEMPLATES is not set")
	}
	bin, err := exec.LookPath("runsc")
	if err != nil {
		t.Fatal(err)
	}
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key := r.Header.Get("X-Key"); key == "injected" {
			io.WriteString(w, "upstream got the key: "+key)
		}
	}))
	defer up.Close()
	pool := x509.NewCertPool()
	pool.AddCert(up.Certificate())

	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := New(Config{
		ID: "n1", Runtime: &runtime.GVisor{Runsc: bin, DataDir: t.TempDir(), TemplatesDir: templates},
		Snapshots: store, IdleTimeout: time.Millisecond, HibernateAfter: time.Millisecond,
		EgressHostAccess: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	defer n.Close()
	_, err = n.Create(t.Context(), proto.NodeCreateRequest{ID: "gvegress", Egress: &proto.EgressPolicy{
		AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool), InterceptTLS: true,
		Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "X-Key", Value: "injected"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	trust := func() *entry {
		e, ok := n.get("gvegress")
		if !ok {
			t.Fatal("the sandbox is gone")
		}
		e.proxy.UpstreamTLS = &tls.Config{RootCAs: pool}
		return e
	}
	check := func(when string) {
		t.Helper()
		e, err := n.acquire(t.Context(), "gvegress")
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		trust()
		run := func(script string) proto.ExecResult {
			r, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Shell: script, Cwd: "/"})
			if err != nil {
				t.Fatalf("%s: %s: %v", when, script, err)
			}
			return r
		}
		// Without the variables that name the CA file: only the trust store.
		// The upstream of this test is on 127.0.0.1, which NO_PROXY exempts.
		curl := "env -u SSL_CERT_FILE -u CURL_CA_BUNDLE -u SSL_CERT_DIR curl -sS --noproxy '' --max-time 10 "
		if r := run(curl + up.URL); r.Stdout != "upstream got the key: ********" {
			t.Fatalf("%s: allowed host: %+v", when, r)
		}
		if r := run(curl + "https://example.com"); r.ExitCode == 0 || !strings.Contains(r.Stderr, "403") {
			t.Fatalf("%s: host outside the allowlist: %+v", when, r)
		}
		if r := run("env -u HTTPS_PROXY -u https_proxy " + curl + up.URL); r.ExitCode == 0 {
			t.Fatalf("%s: the sandbox reaches the host without the proxy: %+v", when, r)
		}
		if r := run("env; cat /etc/ssl/certs/ca-certificates.crt"); strings.Contains(r.Stdout, "injected") || strings.Contains(r.Stdout, "PRIVATE KEY") {
			t.Fatalf("%s: a secret is inside the sandbox", when)
		}
	}
	check("created")

	deadline := time.Now().Add(20 * time.Second)
	for {
		time.Sleep(5 * time.Millisecond)
		n.reap(t.Context())
		if s, err := n.Get("gvegress"); err == nil && s.State == proto.StateHibernated {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sandbox was not hibernated")
		}
	}
	check("restored after hibernation")
}

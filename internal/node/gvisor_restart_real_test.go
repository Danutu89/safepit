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
	"path/filepath"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

func gvisorNode(t *testing.T, dir, templates string) *Node {
	t.Helper()
	// Like the real node: Open cleans up after the previous one.
	rt, err := runtime.Open("gvisor", dir, runtime.Options{})
	if err != nil {
		t.Fatal(err)
	}
	rt.(*runtime.GVisor).TemplatesDir = templates
	return realNode(t, dir, rt)
}

// realNode is a node on dir that hibernates a sandbox as soon as it can.
func realNode(t *testing.T, dir string, rt runtime.Runtime) *Node {
	t.Helper()
	store, err := snapshot.Open("", dir)
	if err != nil {
		t.Fatal(err)
	}
	return New(Config{
		ID: "n1", Runtime: rt,
		Snapshots: store, SnapshotsPrivate: true, StateDir: dir,
		IdleTimeout: time.Millisecond, HibernateAfter: time.Millisecond,
		EgressHostAccess: true, Logger: slog.New(slog.NewTextHandler(os.Stderr, nil)),
	})
}

// TestGVisorNodeHelper is the first life of the node of
// TestRealGVisorHibernatedSurvivesItsNode.
func TestGVisorNodeHelper(t *testing.T) {
	dir := os.Getenv(firstNodeDir)
	if dir == "" {
		t.Skip("helper process of TestRealGVisorHibernatedSurvivesItsNode")
	}
	firstLife(t, gvisorNode(t, dir, os.Getenv("SAFEPIT_TEST_GVISOR_TEMPLATES")), proto.NodeCreateRequest{
		Egress: &proto.EgressPolicy{
			AllowDomains: []string{"127.0.0.1"}, InterceptTLS: true, BlockPrivate: new(bool),
			Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "X-Key", Value: "injected"}},
		},
	})
}

// TestRealGVisorHibernatedSurvivesItsNode ends a node with the runsc in PATH,
// by Close and by kill -9, and resumes its hibernated sandbox in another one:
// files, processes, env, and egress with a new CA. The running one is lost, and
// cleaning up after it leaves the other alone. Needs the template of
// TestRealGVisorEgress.
func TestRealGVisorHibernatedSurvivesItsNode(t *testing.T) {
	templates := os.Getenv("SAFEPIT_TEST_GVISOR_TEMPLATES")
	if templates == "" {
		t.Skip("SAFEPIT_TEST_GVISOR_TEMPLATES is not set")
	}
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key := r.Header.Get("X-Key"); key == "injected" {
			io.WriteString(w, "upstream got the key: "+key) // which the proxy masks on its way back
		}
	}))
	defer up.Close()
	pool := x509.NewCertPool()
	pool.AddCert(up.Certificate())

	for _, how := range []string{"Close", "kill -9"} {
		t.Run(how, func(t *testing.T) {
			dir := shortTempDir(t)
			endFirstNode(t, "TestGVisorNodeHelper", dir, how)
			n := gvisorNode(t, dir, templates)
			defer n.Close()
			e := resumeHibernated(t, n)
			e.proxy.UpstreamTLS = &tls.Config{RootCAs: pool}
			// Only the system trust store: it has the CA of this start.
			guestSays(t, e, "env -u SSL_CERT_FILE -u CURL_CA_BUNDLE -u SSL_CERT_DIR curl -sS --noproxy '' --max-time 10 "+up.URL, "upstream got the key: ********")
			if left, _ := filepath.Glob(filepath.Join(dir, "containers", "running*")); len(left) > 0 {
				t.Errorf("left of the running sandbox: %v", left)
			}
		})
	}
}

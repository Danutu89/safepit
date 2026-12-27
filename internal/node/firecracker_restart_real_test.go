//go:build linux

package node

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

const plainVMM = "SAFEPIT_TEST_FIRECRACKER_PLAIN" // without the jailer

func firecrackerNode(t *testing.T, dir string, noJailer bool) *Node {
	t.Helper()
	rt, err := runtime.Open("firecracker", dir, runtime.Options{NoJailer: noJailer})
	if err != nil {
		t.Fatal(err)
	}
	return realNode(t, dir, smallDisks{rt.(*runtime.Firecracker)})
}

// smallDisks gives sandboxes 100 MiB instead of 4 GiB, which a snapshot would
// write in full.
type smallDisks struct{ *runtime.Firecracker }

func (r smallDisks) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	spec.DiskMiB = 100
	return r.Firecracker.Create(ctx, spec)
}

// TestFirecrackerNodeHelper is the first life of the node of
// TestRealFirecrackerHibernatedSurvivesItsNode.
func TestFirecrackerNodeHelper(t *testing.T) {
	dir := os.Getenv(firstNodeDir)
	if dir == "" {
		t.Skip("helper process of TestRealFirecrackerHibernatedSurvivesItsNode")
	}
	firstLife(t, firecrackerNode(t, dir, os.Getenv(plainVMM) != ""), proto.NodeCreateRequest{
		MemoryMiB: 128,
		Egress: &proto.EgressPolicy{
			AllowDomains: []string{"127.0.0.1"}, InterceptTLS: true, BlockPrivate: new(bool),
			Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "X-Key", Value: "injected", AllowHTTP: true}},
		},
	})
}

// TestRealFirecrackerHibernatedSurvivesItsNode is
// TestRealGVisorHibernatedSurvivesItsNode with microVMs. It needs what
// TestRealFirecrackerLifecycle of internal/runtime does. The template may have
// no TLS client, so egress is checked over http and the new CA by its file.
func TestRealFirecrackerHibernatedSurvivesItsNode(t *testing.T) {
	src := os.Getenv("SAFEPIT_TEST_FIRECRACKER_DATA")
	if src == "" {
		t.Skip("SAFEPIT_TEST_FIRECRACKER_DATA is not set")
	}
	// The proxy masks a credential's value in what a server answers, so the
	// server says whether it got it instead of repeating it.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") == "injected" {
			io.WriteString(w, "upstream got the key")
		} else {
			io.WriteString(w, "upstream got no key")
		}
	}))
	defer up.Close()

	for _, c := range []struct {
		name, how string
		noJailer  bool
	}{
		{"jailer, kill -9", "kill -9", false},
		{"jailer, Close", "Close", false},
		{"plain, kill -9", "kill -9", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := exec.LookPath("jailer"); !c.noJailer && (err != nil || os.Geteuid() != 0) {
				t.Skip("needs root and the jailer in PATH")
			}
			dir := shortTempDir(t)
			for _, name := range []string{"vmlinux", "templates"} {
				if err := os.Symlink(filepath.Join(src, name), filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			var env []string
			if c.noJailer {
				env = append(env, plainVMM+"=1")
			}
			ofRunning := func() []string {
				plain, _ := filepath.Glob(filepath.Join(dir, "vms", "running*"))
				jailed, _ := filepath.Glob(filepath.Join(dir, "vms", "*", "running*"))
				return append(plain, jailed...)
			}
			endFirstNode(t, "TestFirecrackerNodeHelper", dir, c.how, env...)
			if c.how == "kill -9" && len(ofRunning()) == 0 {
				t.Error("a killed node left nothing to clean up")
			}
			n := firecrackerNode(t, dir, c.noJailer)
			defer n.Close()
			if left := ofRunning(); len(left) > 0 {
				t.Errorf("left of the running sandbox: %v", left)
			}
			e := resumeHibernated(t, n)
			guestSays(t, e, "export http_proxy=http://127.0.0.1:3128; wget -qO- "+up.URL+" 2>/dev/null || curl -s --noproxy '' "+up.URL, "upstream got the key")
			ca := string(e.proxy.CACertPEM())
			guestSays(t, e, `cat "$SAFEPIT_CA_CERT"`, ca)
			r, err := e.guestCli.Exec(t.Context(), proto.ExecRequest{Shell: "cat /etc/ssl/certs/ca-certificates.crt", Cwd: "/"})
			if err != nil || !strings.Contains(r.Stdout, strings.TrimSpace(ca)) {
				t.Errorf("the system trust store doesn't have the CA of this start: %+v %v", r, err)
			}
		})
	}
}

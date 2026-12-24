package app

import (
	"os"
	"path/filepath"
	"testing"
)

// Replicas that start together on one data dir must agree on its secrets.
func TestSecretsAgreeAcrossConcurrentStarts(t *testing.T) {
	t.Setenv("SAFEPIT_PREVIEW_SECRET", "")
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "")
	for name, get := range map[string]func(*Config) (string, error){"preview": previewSecret, "cluster": clusterSecret} {
		t.Run(name, func(t *testing.T) {
			for range 20 {
				cfg := &Config{DataDir: t.TempDir()}
				const n = 8
				start := make(chan struct{})
				type result struct {
					secret string
					err    error
				}
				got := make(chan result, n)
				for range n {
					go func() {
						<-start
						s, err := get(cfg)
						got <- result{s, err}
					}()
				}
				close(start)
				seen := map[string]bool{}
				for range n {
					r := <-got
					if r.err != nil {
						t.Fatal(r.err)
					}
					seen[r.secret] = true
				}
				saved, err := get(cfg)
				if err != nil || len(seen) != 1 || !seen[saved] {
					t.Fatalf("%d different secrets for one data dir (err %v)", len(seen), err)
				}
				if ents, _ := os.ReadDir(cfg.DataDir); len(ents) != 1 {
					t.Fatalf("files left behind: %v", ents)
				}
				if fi, err := os.Stat(filepath.Join(cfg.DataDir, name+"-secret")); err != nil || fi.Mode().Perm() != 0o600 {
					t.Fatalf("secret file: %v %v", fi, err)
				}
			}
		})
	}
}

// A secret that cannot be read must stop the start, not be replaced.
func TestUnreadableSecretIsNotReplaced(t *testing.T) {
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "")
	cfg := &Config{DataDir: t.TempDir()}
	path := filepath.Join(cfg.DataDir, "cluster-secret")
	if err := os.WriteFile(path, []byte("old\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("running as root: file modes do not apply")
	}
	if s, err := clusterSecret(cfg); err == nil {
		t.Fatalf("got a new secret (%d bytes) instead of an error", len(s))
	}
}

// A command that needs the server's secret reads it, and never makes one.
func TestReadClusterSecret(t *testing.T) {
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "")
	cfg := &Config{DataDir: t.TempDir()}
	if s, err := ReadClusterSecret(cfg.DataDir); err == nil {
		t.Errorf("without a file: %q", s)
	}
	if ents, _ := os.ReadDir(cfg.DataDir); len(ents) != 0 {
		t.Fatalf("left behind: %v", ents)
	}
	want, err := clusterSecret(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := ReadClusterSecret(cfg.DataDir); err != nil || s != want {
		t.Errorf("not the server's: %v", err)
	}
	t.Setenv("SAFEPIT_CLUSTER_SECRET", "from-env")
	if s, err := ReadClusterSecret(cfg.DataDir); err != nil || s != "from-env" {
		t.Errorf("not the one in the environment: %v", err)
	}
}

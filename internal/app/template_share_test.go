package app

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePEM(t *testing.T, name string, mode os.FileMode, blocks ...*pem.Block) string {
	t.Helper()
	var b []byte
	for _, p := range blocks {
		b = append(b, pem.EncodeToMemory(p)...)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, b, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func keyBlocks(t *testing.T, key any, pub any) (private, public *pem.Block) {
	t.Helper()
	k, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	p, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return &pem.Block{Type: "PRIVATE KEY", Bytes: k}, &pem.Block{Type: "PUBLIC KEY", Bytes: p}
}

func TestTemplateShare(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	private, public := keyBlocks(t, key, pub)
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecPrivate, ecPublic := keyBlocks(t, ec, ec.Public())
	const store = "s3://bucket/x?endpoint=https://s3.example"
	keyFile, pubFile := writePEM(t, "key", 0o600, private), writePEM(t, "pub", 0o644, public, public)

	if s, err := templateShare(&Config{Snapshots: store}); s != nil || err != nil {
		t.Errorf("shared without a flag: %v, %v", s, err)
	}
	s, err := templateShare(&Config{Snapshots: store, TemplateSnapshotsTrust: pubFile, TemplateSnapshotsSign: keyFile})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Sign.Equal(key) || len(s.Trust) != 2 || !s.Trust[0].Equal(pub) || s.Store == nil {
		t.Errorf("other keys than in the files, or no store")
	}

	junk := filepath.Join(t.TempDir(), "junk")
	if err := os.WriteFile(junk, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	for want, cfg := range map[string]Config{
		"--template-snapshots-trust needs a store that nodes share":              {TemplateSnapshotsTrust: pubFile},
		"--template-snapshots-sign needs a store that nodes share":               {TemplateSnapshotsSign: keyFile, Snapshots: "disk:/x"},
		"--template-snapshots-sign needs the template snapshots that --no-":      {TemplateSnapshotsSign: keyFile, Snapshots: store, NoTemplateSnapshots: true},
		"--template-snapshots-trust " + keyFile + `: it has a "PRIVATE KEY"`:     {TemplateSnapshotsTrust: keyFile, Snapshots: store},
		"--template-snapshots-trust " + junk + ": it is not a PEM file":          {TemplateSnapshotsTrust: junk, Snapshots: store},
		"--template-snapshots-trust " + junk + "x: no such file":                 {TemplateSnapshotsTrust: junk + "x", Snapshots: store},
		"--template-snapshots-sign " + pubFile + ": other users of this machine": {TemplateSnapshotsSign: pubFile, Snapshots: store},
		"--template-snapshots-sign " + junk + ": it is not a PEM file":           {TemplateSnapshotsSign: junk, Snapshots: store},
		"--template-snapshots-sign " + junk + "x: no such file":                  {TemplateSnapshotsSign: junk + "x", Snapshots: store},
		"--template-snapshots-sign %PUB%: want one private key":                  {TemplateSnapshotsSign: writePEM(t, "p", 0o600, public), Snapshots: store},
		"--template-snapshots-sign %EC%: its key is not an Ed25519 key":          {TemplateSnapshotsSign: writePEM(t, "e", 0o600, ecPrivate), Snapshots: store},
		"--template-snapshots-trust %EC%: one of its keys is not an Ed25519 key": {TemplateSnapshotsTrust: writePEM(t, "q", 0o600, public, ecPublic), Snapshots: store},
		"--template-snapshots-sign %BAD%: its private key can't be read":         {TemplateSnapshotsSign: writePEM(t, "b", 0o600, &pem.Block{Type: "PRIVATE KEY", Bytes: []byte("x")}), Snapshots: store},
	} {
		for _, name := range []string{"%PUB%", "%EC%", "%BAD%"} {
			want = strings.Replace(want, name, cfg.TemplateSnapshotsSign+cfg.TemplateSnapshotsTrust, 1)
		}
		cfg.Role, cfg.DataDir, cfg.Store = "gateway", t.TempDir(), "sqlite"
		a, err := Start(t.Context(), cfg)
		if err == nil {
			a.Close()
			t.Errorf("%s: started", want)
			continue
		}
		if !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q does not start with %q", err, want)
		}
		if left, _ := filepath.Glob(filepath.Join(cfg.DataDir, "*")); len(left) != 0 {
			t.Errorf("%s: left in the data dir: %v", want, left)
		}
	}
}

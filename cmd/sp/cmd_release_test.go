package main

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sprelease "github.com/Danutu89/safepit/internal/release"
)

func runRelease(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runCLI(t, "", func() error { return cmdRelease(args) })
}

// noKey fails when the private key is in what a command printed.
func noKey(t *testing.T, key string, texts ...string) {
	t.Helper()
	for _, s := range texts {
		if strings.Contains(s, strings.TrimSpace(key)) {
			t.Errorf("the private key was printed: %q", s)
		}
	}
}

func TestReleaseKeygenSignVerify(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "release.key")
	out, errOut, err := runRelease(t, "keygen", "--out", keyFile)
	if err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(keyFile); st.Mode().Perm() != 0o600 {
		t.Errorf("mode of the key file: %v", st.Mode())
	}
	noKey(t, string(key), out, errOut)
	k, err := sprelease.ParsePrivateKey(string(key))
	if err != nil {
		t.Fatal(err)
	}
	pub := sprelease.PublicKeyOf(k)
	if !strings.Contains(out, pub) {
		t.Errorf("keygen did not print the public key: %q", out)
	}
	// It never overwrites a key.
	if _, _, err := runRelease(t, "keygen", "--out", keyFile); err == nil {
		t.Error("keygen overwrote a key file")
	}

	t.Setenv("SAFEPIT_RELEASE_KEY", "")
	out, errOut, err = runRelease(t, "public-key", "--key-file", keyFile)
	if err != nil || strings.TrimSpace(out) != pub {
		t.Errorf("public-key: %q, %v; want %s", out, err, pub)
	}
	noKey(t, string(key), out, errOut)

	sums := filepath.Join(dir, "SHA256SUMS")
	os.WriteFile(sums, []byte("00  safepit-linux-amd64\n"), 0o644)
	// From the environment, as release.yml gives it.
	t.Setenv("SAFEPIT_RELEASE_KEY", string(key))
	out, errOut, err = runRelease(t, "sign", sums)
	if err != nil {
		t.Fatal(err)
	}
	noKey(t, string(key), out, errOut)
	sig, err := os.ReadFile(sums + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(sums)
	if err := sprelease.Verify([]ed25519.PublicKey{k.Public().(ed25519.PublicKey)}, b, sig); err != nil {
		t.Errorf("the signature: %v", err)
	}

	_, _, err = runRelease(t, "verify", "--public-key", pub, dir)
	if err != nil {
		t.Errorf("verify: %v", err)
	}
	os.WriteFile(sums, []byte("01  safepit-linux-amd64\n"), 0o644)
	_, _, err = runRelease(t, "verify", "--public-key", pub, dir)
	wantErr(t, err, "not one of a release key")
}

func TestReleaseKeyNeverFromArgs(t *testing.T) {
	t.Setenv("SAFEPIT_RELEASE_KEY", "")
	priv, _, _ := sprelease.GenerateKey(nil)
	sums := filepath.Join(t.TempDir(), "SHA256SUMS")
	os.WriteFile(sums, []byte("x\n"), 0o644)
	_, _, err := runRelease(t, "sign", sums)
	wantErr(t, err, "SAFEPIT_RELEASE_KEY")
	// A key where a file name goes is not echoed.
	out, errOut, err := runRelease(t, "sign", "--key-file", priv, sums)
	if err == nil {
		t.Error("a key in the arguments was used")
	}
	noKey(t, priv, out, errOut, err.Error())
	t.Setenv("SAFEPIT_RELEASE_KEY", "not a key")
	_, _, err = runRelease(t, "sign", sums)
	wantErr(t, err, "base64 of 32 bytes")
	if _, err := os.Stat(sums + ".sig"); err == nil {
		t.Error("a failed sign wrote a signature")
	}
}

func TestReleaseVerifyRules(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte("x\n"), 0o644)
	replace(t, &releaseKeys, func() []ed25519.PublicKey { return nil })
	out, errOut, err := runRelease(t, "verify", dir)
	if err != nil || !strings.Contains(out+errOut, "this build knows no release key, only checksums are checked") {
		t.Errorf("no keys: %q %q %v", out, errOut, err)
	}
	k, _, _ := sprelease.GenerateKey(nil)
	pk, _ := sprelease.ParsePrivateKey(k)
	replace(t, &releaseKeys, func() []ed25519.PublicKey { return []ed25519.PublicKey{pk.Public().(ed25519.PublicKey)} })
	_, _, err = runRelease(t, "verify", dir)
	wantErr(t, err, "not signed")
}

func TestReleasePins(t *testing.T) {
	out, _, err := runRelease(t, "pins", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var p sprelease.Pins
	if err := json.Unmarshal([]byte(out), &p); err != nil || p.Firecracker.Version == "" || p.GVisor.Version == "" {
		t.Errorf("pins: %q, %v", out, err)
	}
}

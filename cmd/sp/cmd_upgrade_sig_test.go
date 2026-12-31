package main

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sprelease "github.com/Danutu89/safepit/internal/release"
)

// releaseKey makes this build one that trusts a new key, and returns it.
func releaseKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	s, _, err := sprelease.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := sprelease.ParsePrivateKey(s)
	replace(t, &releaseKeys, func() []ed25519.PublicKey { return []ed25519.PublicKey{k.Public().(ed25519.PublicKey)} })
	return k
}

func signed(rel fakeRelease, k ed25519.PrivateKey) fakeRelease {
	rel[sprelease.SigFile] = string(sprelease.Sign(k, []byte(rel["SHA256SUMS"])))
	return rel
}

func TestUpgradeSignatures(t *testing.T) {
	t.Run("no key in the build", func(t *testing.T) {
		in := installSP(t, "0.1.0")
		replace(t, &releaseKeys, func() []ed25519.PublicKey { return nil })
		(&fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{"v0.2.0": release("v0.2.0")}}).serve(t)
		_, stderr, err := runCLI(t, "", func() error { return cmdUpgrade(nil) })
		if err != nil || !strings.Contains(stderr, noReleaseKey) {
			t.Errorf("stderr %q, %v; want %q", stderr, err, noReleaseKey)
		}
		in.has(t, "0.2.0")
	})

	k := releaseKey(t)
	otherSeed, _, _ := sprelease.GenerateKey(nil)
	other, _ := sprelease.ParsePrivateKey(otherSeed)
	for _, tc := range []struct {
		name, err string
		rel       fakeRelease
	}{
		{"unsigned", "is not signed", release("v0.2.0")},
		{"another key", "not one of a release key", signed(release("v0.2.0"), other)},
		{"signature of other sums", "not one of a release key", func() fakeRelease {
			rel := signed(release("v0.2.0"), k)
			rel["SHA256SUMS"] += "\n"
			return rel
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := installSP(t, "0.1.0")
			g := &fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{"v0.2.0": tc.rel}}
			g.serve(t)
			_, err := runUpgrade(t)
			wantErr(t, err, tc.err)
			wantErr(t, err, "nothing was changed")
			in.has(t, "0.1.0")
			if g.binaries() != 0 {
				t.Errorf("the binary of a release that is not signed was downloaded: %v", g.asked)
			}
		})
	}
	t.Run("signed", func(t *testing.T) {
		in := installSP(t, "0.1.0")
		(&fakeGitHub{latest: "v0.2.0", releases: map[string]fakeRelease{"v0.2.0": signed(release("v0.2.0"), k)}}).serve(t)
		out, err := runUpgrade(t)
		wantOut(t, out, err, "0.1.0 -> 0.2.0")
		in.has(t, "0.2.0")
	})

	// A directory on this machine is a build of the operator's own: without a
	// signature it is taken, with a wrong one never.
	t.Run("directory on this machine", func(t *testing.T) {
		in := installSP(t, "0.1.0")
		dir := t.TempDir()
		write := func(rel fakeRelease) {
			os.Remove(filepath.Join(dir, sprelease.SigFile))
			for name, body := range rel {
				os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)
			}
		}
		t.Setenv("SAFEPIT_DOWNLOAD_URL", "file://"+dir)
		write(signed(release("v0.2.0"), other))
		_, err := runUpgrade(t)
		wantErr(t, err, "not one of a release key")
		in.has(t, "0.1.0")
		write(release("v0.2.0"))
		_, stderr, err := runCLI(t, "", func() error { return cmdUpgrade(nil) })
		if err != nil || !strings.Contains(stderr, "not signed: taken as a build of your own") {
			t.Errorf("stderr %q, %v", stderr, err)
		}
		in.has(t, "0.2.0")
	})
}

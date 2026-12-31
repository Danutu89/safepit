package release

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func newKey(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	priv, pub, err := GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	k, err := ParsePrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParsePublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return k, p
}

func TestSignAndVerify(t *testing.T) {
	k, pub := newKey(t)
	other, otherPub := newKey(t)
	sums := []byte("0123  safepit-linux-amd64\n")
	sig := Sign(k, sums)
	if !bytes.HasSuffix(sig, []byte("\n")) || bytes.Count(sig, []byte("\n")) != 1 {
		t.Fatalf("a signature is one line: %q", sig)
	}

	if err := Verify([]ed25519.PublicKey{pub}, sums, sig); err != nil {
		t.Errorf("good signature: %v", err)
	}
	// Two keys may be valid at a time, and a file may have a line for each.
	both := append(Sign(other, sums), sig...)
	for _, keys := range [][]ed25519.PublicKey{{pub}, {otherPub}, {otherPub, pub}} {
		if err := Verify(keys, sums, both); err != nil {
			t.Errorf("two signatures, keys %d: %v", len(keys), err)
		}
	}
	for name, c := range map[string]struct {
		keys []ed25519.PublicKey
		sums []byte
		sig  []byte
	}{
		"another key":     {[]ed25519.PublicKey{otherPub}, sums, sig},
		"changed sums":    {[]ed25519.PublicKey{pub}, []byte("0124  safepit-linux-amd64\n"), sig},
		"empty":           {[]ed25519.PublicKey{pub}, sums, nil},
		"not base64":      {[]ed25519.PublicKey{pub}, sums, []byte("%%%\n")},
		"short signature": {[]ed25519.PublicKey{pub}, sums, []byte(base64.StdEncoding.EncodeToString([]byte("abc")) + "\n")},
	} {
		if err := Verify(c.keys, c.sums, c.sig); !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s: %v, want ErrBadSignature", name, err)
		}
	}
}

func TestCheck(t *testing.T) {
	k, pub := newKey(t)
	sums := []byte("0123  sp\n")
	sig := Sign(k, sums)

	// No key in the build: nothing can be checked, whatever is there.
	for _, s := range [][]byte{nil, sig, []byte("junk\n")} {
		if st, err := Check(nil, sums, s, s != nil); st != NoKeys || err != nil {
			t.Errorf("no keys, signature %q: %v, %v", s, st, err)
		}
	}
	if st, err := Check([]ed25519.PublicKey{pub}, sums, sig, true); st != Signed || err != nil {
		t.Errorf("signed: %v, %v", st, err)
	}
	if _, err := Check([]ed25519.PublicKey{pub}, sums, nil, false); !errors.Is(err, ErrUnsigned) {
		t.Errorf("unsigned: %v, want ErrUnsigned", err)
	}
	if _, err := Check([]ed25519.PublicKey{pub}, []byte("other\n"), sig, true); !errors.Is(err, ErrBadSignature) {
		t.Errorf("wrongly signed: %v, want ErrBadSignature", err)
	}
}

func TestKeyFormats(t *testing.T) {
	priv, pub, err := GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	k, err := ParsePrivateKey(" " + priv + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := PublicKeyOf(k); got != pub {
		t.Errorf("public key of the private one: %q, want %q", got, pub)
	}
	for _, bad := range []string{"", "x", base64.StdEncoding.EncodeToString(make([]byte, 31)), pub + pub} {
		if _, err := ParsePrivateKey(bad); err == nil {
			t.Errorf("private key %q was taken", bad)
		} else if strings.Contains(err.Error(), bad) && bad != "" {
			t.Errorf("the error repeats the key: %v", err)
		}
		if _, err := ParsePublicKey(bad); err == nil {
			t.Errorf("public key %q was taken", bad)
		}
	}
}

// The keys a build trusts must all be keys: a typo would make every release
// look unsigned.
func TestTrustedKeysParse(t *testing.T) {
	keys, err := parseKeys(trustedKeys)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != len(trustedKeys) {
		t.Fatalf("%d keys of %d", len(keys), len(trustedKeys))
	}
	if len(trustedKeys) > 2 {
		t.Errorf("%d keys are trusted; at most two, while one replaces the other", len(trustedKeys))
	}
	if _, err := parseKeys([]string{"nope"}); err == nil {
		t.Error("a list with a bad key was taken")
	}
}

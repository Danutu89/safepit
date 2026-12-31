// Package release signs the list of checksums of a release, and checks it.
//
// Checksums come from the same place as the files: they protect against a
// broken download, not against a stolen release. So the release workflow signs
// SHA256SUMS with a private key that only it has, and sp knows the public keys
// (keys.go). The formats, all in standard base64 with padding:
//
//	public key      the 32 bytes of an Ed25519 public key
//	private key     the 32-byte seed of an Ed25519 key (RFC 8032)
//	SHA256SUMS.sig  one line for each signature: the 64 bytes of an Ed25519
//	                signature of the exact bytes of SHA256SUMS
//
// A file may have two lines while one key replaces another, so that the sp of
// either key can check it.
package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// SumsFile and SigFile are the names of the files in a release.
	SumsFile = "SHA256SUMS"
	SigFile  = "SHA256SUMS.sig"
	// MaxSig is the largest SHA256SUMS.sig that is read.
	MaxSig = 4 << 10
)

var (
	// ErrUnsigned is a release without SHA256SUMS.sig, for a build that knows keys.
	ErrUnsigned = errors.New("the release is not signed")
	// ErrBadSignature is a signature that none of the keys made.
	ErrBadSignature = errors.New("the signature of SHA256SUMS is not one of a release key")
)

// Status is what Check could tell.
type Status int

const (
	// NoKeys: this build knows no release key, so only the checksums count.
	NoKeys Status = iota
	// Signed: a key of this build signed the checksums.
	Signed
)

// Keys are the public keys this build trusts.
func Keys() []ed25519.PublicKey {
	keys, err := parseKeys(trustedKeys)
	if err != nil {
		panic(err) // a test keeps this from happening
	}
	return keys
}

func parseKeys(list []string) ([]ed25519.PublicKey, error) {
	var keys []ed25519.PublicKey
	for i, s := range list {
		k, err := ParsePublicKey(s)
		if err != nil {
			return nil, fmt.Errorf("release: trusted key %d: %w", i+1, err)
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// Check is the rule for a release: with no keys nothing is checked; with keys,
// a missing signature (hasSig false) or a wrong one is refused.
func Check(keys []ed25519.PublicKey, sums, sig []byte, hasSig bool) (Status, error) {
	if len(keys) == 0 {
		return NoKeys, nil
	}
	if !hasSig {
		return Signed, ErrUnsigned
	}
	return Signed, Verify(keys, sums, sig)
}

// Verify succeeds when a line of sig is a signature of sums by one of keys.
func Verify(keys []ed25519.PublicKey, sums, sig []byte) error {
	for _, line := range bytes.Split(sig, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		s, err := base64.StdEncoding.DecodeString(string(line))
		if err != nil || len(s) != ed25519.SignatureSize {
			continue
		}
		for _, k := range keys {
			if ed25519.Verify(k, sums, s) {
				return nil
			}
		}
	}
	return ErrBadSignature
}

// Sign returns a line of SHA256SUMS.sig.
func Sign(k ed25519.PrivateKey, sums []byte) []byte {
	return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(k, sums)) + "\n")
}

// GenerateKey makes a key pair from r, or from crypto/rand when it is nil.
func GenerateKey(r io.Reader) (private, public string, err error) {
	if r == nil {
		r = rand.Reader
	}
	pub, k, err := ed25519.GenerateKey(r)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(k.Seed()), base64.StdEncoding.EncodeToString(pub), nil
}

// ParsePrivateKey reads a private key. Its errors never repeat it.
func ParsePrivateKey(s string) (ed25519.PrivateKey, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != ed25519.SeedSize {
		return nil, errors.New("a release key is the base64 of 32 bytes (sp release keygen makes one)")
	}
	return ed25519.NewKeyFromSeed(b), nil
}

// ParsePublicKey reads a public key.
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("a public release key is the base64 of 32 bytes")
	}
	return ed25519.PublicKey(b), nil
}

// PublicKeyOf is the public key of k, as keys.go has it.
func PublicKeyOf(k ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(k.Public().(ed25519.PublicKey))
}

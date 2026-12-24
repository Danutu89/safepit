package cluster

import (
	"strings"
	"testing"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	const key = "cluster-value-for-tests"
	const plain = "spn_test-token-value"
	enc1, err := Encrypt(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	enc2, err := Encrypt(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	if enc1 == plain || strings.Contains(enc1, plain) {
		t.Fatalf("ciphertext contains plaintext: %q", enc1)
	}
	if enc1 == enc2 {
		t.Fatal("nonce is not random: two encryptions are identical")
	}
	got, err := Decrypt(key, enc1)
	if err != nil || got != plain {
		t.Fatalf("decrypt: %q %v", got, err)
	}
	if _, err := Decrypt("other-value", enc1); err == nil {
		t.Fatal("decrypt with wrong key succeeded")
	}
	if _, err := Decrypt(key, "not-base64!!"); err == nil {
		t.Fatal("malformed ciphertext accepted")
	}
	if _, err := Encrypt("", plain); err == nil {
		t.Fatal("empty key accepted")
	}
}

// Package cluster holds the small primitives shared by HA gateway code:
// encryption of tokens at rest under a key derived from the cluster secret.
package cluster

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
)

// tokenKeyLabel is a distinct derivation label so the encryption key is not
// the raw cluster secret (which also authenticates relay calls).
const tokenKeyLabel = "sp token encryption v1"

// tokenKey derives a 32-byte AES-256 key from the cluster secret (HMAC-SHA256
// with a distinct label).
func tokenKey(clusterKey string) []byte {
	mac := hmac.New(sha256.New, []byte(clusterKey))
	mac.Write([]byte(tokenKeyLabel))
	return mac.Sum(nil)
}

// Encrypt seals plaintext with AES-256-GCM under a key derived from
// clusterKey, using a fresh random nonce. The result is base64 (raw,
// std encoding) of nonce || ciphertext || tag.
func Encrypt(clusterKey, plaintext string) (string, error) {
	if clusterKey == "" {
		return "", errors.New("cluster: empty cluster key")
	}
	block, err := aes.NewCipher(tokenKey(clusterKey))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := make([]byte, len(nonce), len(nonce)+len(plaintext)+gcm.Overhead())
	copy(out, nonce)
	out = gcm.Seal(out, nonce, []byte(plaintext), nil)
	return base64.RawStdEncoding.EncodeToString(out), nil
}

// Decrypt opens a value produced by Encrypt with the same cluster key.
// Errors never contain the ciphertext or the key.
func Decrypt(clusterKey, encoded string) (string, error) {
	if clusterKey == "" {
		return "", errors.New("cluster: empty cluster key")
	}
	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	// The decoder skips line breaks and ignores the unused bits of the last
	// character: only the exact text Encrypt returned is accepted.
	if err != nil || base64.RawStdEncoding.EncodeToString(raw) != encoded {
		return "", errors.New("cluster: malformed encrypted value")
	}
	block, err := aes.NewCipher(tokenKey(clusterKey))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return "", errors.New("cluster: encrypted value too short")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", errors.New("cluster: cannot decrypt value with this cluster key")
	}
	return string(pt), nil
}

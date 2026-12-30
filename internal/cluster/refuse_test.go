package cluster

import (
	"encoding/base64"
	"strings"
	"testing"
)

// A value that can't be opened is refused, and the error shows nothing of it.
func TestDecryptRefuses(t *testing.T) {
	const key = "cluster-value-for-tests"
	enc, err := Encrypt(key, "spn_plain")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawStdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	changed := append([]byte{}, raw...)
	changed[len(changed)-1] ^= 1
	for name, c := range map[string]struct{ key, value string }{
		"no key":              {"", enc},
		"another key":         {"other", enc},
		"empty":               {key, ""},
		"only a nonce":        {key, base64.RawStdEncoding.EncodeToString(raw[:12])},
		"changed":             {key, base64.RawStdEncoding.EncodeToString(changed)},
		"cut":                 {key, base64.RawStdEncoding.EncodeToString(raw[:len(raw)-1])},
		"with a line break":   {key, enc[:8] + "\n" + enc[8:]},
		"with padding":        {key, enc + "="},
		"in the URL alphabet": {key, "-_" + enc},
	} {
		got, err := Decrypt(c.key, c.value)
		if err == nil || got != "" {
			t.Errorf("%s: %q, %v", name, got, err)
			continue
		}
		if len(c.value) > 8 && strings.Contains(err.Error(), c.value[:8]) || strings.Contains(err.Error(), key) {
			t.Errorf("%s: the error shows the value or the key: %v", name, err)
		}
	}
}

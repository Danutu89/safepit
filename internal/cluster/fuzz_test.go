package cluster

import (
	"strings"
	"testing"
)

// FuzzCodec: what was encrypted comes back, and only with the same key and the
// same text: any other text, however close, is refused.
func FuzzCodec(f *testing.F) {
	f.Add("cluster-key", "spn_0123", uint(0), byte('A'), "other")
	f.Add("cluster-key", "", uint(5), byte('\n'), "")
	f.Add("k", "a", uint(38), byte('B'), "k ")
	f.Add("k", "ab", uint(39), byte('B'), "K")
	f.Add("\x00", "\xff\x00", uint(1<<20), byte('='), "\x00\x00")
	f.Fuzz(func(t *testing.T, key, plain string, pos uint, b byte, otherKey string) {
		enc, err := Encrypt(key, plain)
		if key == "" {
			if err == nil {
				t.Fatal("encrypted with an empty key")
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if got, err := Decrypt(key, enc); err != nil || got != plain {
			t.Fatalf("round trip of %q: %q, %v", plain, got, err)
		}
		// HMAC pads a short key with zero bytes.
		if strings.TrimRight(otherKey, "\x00") != strings.TrimRight(key, "\x00") {
			if got, err := Decrypt(otherKey, enc); err == nil {
				t.Fatalf("key %q opened a value of key %q: %q", otherKey, key, got)
			}
		}
		at := int(pos % uint(len(enc)))
		changed := []string{
			enc[:at] + string([]byte{b}) + enc[at+1:], // replaced
			enc[:at] + string([]byte{b}) + enc[at:],   // inserted
			enc[:at] + enc[at+1:],                     // removed
			enc[:at],
			enc + string([]byte{b}),
			enc + enc,
		}
		for _, c := range changed {
			if c == enc {
				continue
			}
			got, err := Decrypt(key, c)
			if err == nil {
				t.Fatalf("%q was accepted in place of %q and gave %q", c, enc, got)
			}
			if len(c) > 8 && strings.Contains(err.Error(), c) {
				t.Fatalf("the error shows the value: %v", err)
			}
		}
	})
}

// FuzzDecrypt: text nobody encrypted is refused with an error.
func FuzzDecrypt(f *testing.F) {
	f.Add("k", "")
	f.Add("k", "AAAA")
	f.Add("", "AAAA")
	f.Add("k", strings.Repeat("A", 38))
	f.Add("k", strings.Repeat("A", 64)+"==")
	f.Fuzz(func(t *testing.T, key, enc string) {
		if got, err := Decrypt(key, enc); err == nil {
			t.Fatalf("Decrypt(%q, %q) = %q", key, enc, got)
		}
	})
}

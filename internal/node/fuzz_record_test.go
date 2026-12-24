package node

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// FuzzHibernateRecord changes a saved record in any way, or reads it as
// another sandbox's or with another key: it is refused, and the error says
// nothing of what was in it. Unchanged, it comes back whole.
func FuzzHibernateRecord(f *testing.F) {
	f.Add("sb1", "top secret value", uint16(0), byte(0), uint16(0), "")
	f.Add("sb1", "top secret value", uint16(40), byte(1), uint16(0), "")
	f.Add("sb-2", "x\x00\xff", uint16(0), byte(0), uint16(1), "")
	f.Add("sb_3", "", uint16(0), byte(0), uint16(0), "tail")
	f.Fuzz(func(t *testing.T, id, secret string, at uint16, flip byte, cut uint16, tail string) {
		if !validRecordID(id) {
			if s := newHibernateStore(t.TempDir()); s.begin(id) == nil {
				t.Fatalf("id %q became a file", id)
			}
			return
		}
		s := newHibernateStore(t.TempDir())
		if _, _, err := s.open(); err != nil {
			t.Fatal(err)
		}
		defer s.close()
		rec := &hibernateRecord{
			Spec:     runtime.Spec{ID: id, Env: map[string]string{"K": secret}},
			Egress:   &proto.EgressPolicy{Credentials: []proto.Credential{{Domain: "a.example", Header: "H", Value: secret}}},
			Manifest: &snapshot.Manifest{SandboxID: id},
		}
		if err := s.save(id, rec); err != nil {
			t.Fatal(err)
		}
		key, err := s.key(false)
		if err != nil {
			t.Fatal(err)
		}
		path := s.path(id, recordSuffix)
		sealed, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(secret) > 7 && bytes.Contains(sealed, []byte(secret)) {
			t.Fatal("the secret is in the file")
		}
		got, err := s.read(key, id)
		// JSON has no way to say bytes that aren't UTF-8.
		if want := strings.ToValidUTF8(secret, "\ufffd"); err != nil ||
			strings.ToValidUTF8(secret, "") == secret && (got.Spec.Env["K"] != want || got.Egress.Credentials[0].Value != want) {
			t.Fatalf("read back %+v, %v", got, err)
		}

		refused := func(what string, key []byte, id string) {
			t.Helper()
			r, err := s.read(key, id)
			if err == nil || r != nil {
				t.Fatalf("%s: accepted", what)
			}
			if msg := err.Error(); len(secret) > 7 && strings.Contains(msg, secret) || strings.Contains(msg, hex.EncodeToString(key)) {
				t.Fatalf("%s: %q tells too much", what, msg)
			}
		}
		changed := bytes.Clone(sealed)
		changed[int(at)%len(changed)] ^= flip
		changed = append(changed[:len(changed)-int(cut)%len(changed)], tail...)
		if !bytes.Equal(changed, sealed) {
			if err := os.WriteFile(path, changed, 0o600); err != nil {
				t.Fatal(err)
			}
			refused("a changed record", key, id)
		}
		if err := os.WriteFile(path, sealed, 0o600); err != nil {
			t.Fatal(err)
		}
		other := bytes.Clone(key)
		other[int(at)%32] ^= flip | 1
		refused("another key", other, id)
		if err := os.WriteFile(s.path(id+"x", recordSuffix), sealed, 0o600); err != nil {
			t.Fatal(err)
		}
		refused("another sandbox's record", key, id+"x")
	})
}

// FuzzHibernateKey: a key file is 32 bytes in hex or nothing, and a file that
// is there is never replaced.
func FuzzHibernateKey(f *testing.F) {
	f.Add([]byte(strings.Repeat("0a", 32) + "\n"))
	f.Add([]byte(strings.Repeat("0a", 31)))
	f.Add([]byte(""))
	f.Add([]byte(strings.Repeat("0A", 33)))
	f.Add([]byte("\n" + strings.Repeat("Fe", 32)))
	f.Fuzz(func(t *testing.T, b []byte) {
		s := newHibernateStore(t.TempDir())
		if err := os.WriteFile(s.keyPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
		k, err := s.key(true)
		if now, _ := os.ReadFile(s.keyPath); !bytes.Equal(now, b) {
			t.Fatalf("the key file became %q", now)
		}
		text := strings.ToLower(strings.TrimSpace(string(b)))
		if want := len(text) == 64 && strings.Trim(text, "0123456789abcdef") == ""; want != (err == nil) {
			t.Fatalf("%q: %v", b, err)
		} else if want && hex.EncodeToString(k) != text {
			t.Fatalf("%q read as %x", b, k)
		} else if !want && !errors.Is(err, errBadKey) {
			t.Fatalf("%q: %v", b, err)
		}
		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(s.keyPath), recordTmp+"*")); len(left) > 0 {
			t.Fatalf("left %q", left)
		}
	})
}

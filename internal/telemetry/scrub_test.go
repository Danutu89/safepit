package telemetry

import (
	"os"
	"strings"
	"testing"
)

func writeFile(path, s string) error { return os.WriteFile(path, []byte(s), 0o600) }

func TestScrub(t *testing.T) {
	for _, tc := range []struct{ in, secret string }{
		{"Authorization: Bearer abc.def-ghi", "abc.def-ghi"},
		{"GET https://user:hunter2@example.com/x", "hunter2"},
		{"url /v1/x?token=s3cr3tvalue&b=1", "s3cr3tvalue"},
		{`{"password":"p4ssw0rd!"}`, "p4ssw0rd!"},
		{"key sp_eu_0123456789abcdef0123456789abcdef0123456789abcdef refused", "0123456789abcdef0123456789abcdef"},
		{"join spj_0123456789abcdef0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef"},
		{"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U", "dozjgNryP4J3jVmNHl0w5N"},
		{"anthropic sk-ant-api03-AbCdEfGhIjKlMnOpQrStUv", "AbCdEfGhIjKlMnOpQrStUv"},
		{"github ghp_0123456789abcdefABCDEF0123456789abcd", "0123456789abcdefABCDEF"},
		{"aws AKIAIOSFODNN7EXAMPLE x", "AKIAIOSFODNN7EXAMPLE"},
		{"blob aB3dE5gH7jK9mN1pQ3sT5vX7zA9cE1gI3kM5", "aB3dE5gH7jK9mN1pQ3sT5vX7zA9cE1gI3kM5"},
		{"-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg\n-----END PRIVATE KEY-----", "MIIEvQIBADANBg"},
		{"X-Amz-Signature=abcdef0123456789", "abcdef0123456789"},
	} {
		got := Scrub(tc.in)
		if strings.Contains(got, tc.secret) {
			t.Errorf("Scrub(%q) = %q", tc.in, got)
		}
	}
	// What says what happened stays.
	for _, keep := range []string{
		"sandbox sb_a1b2c3d4e5f6g7h8 not found",
		"runtime/firecracker: guest sb_x did not answer /healthz: context deadline exceeded",
		"POST /v1/sandboxes/{id}/exec",
		"snapshot sandboxes/sb_1/mem took 57ms",
		"the node refused the gateway's token",
	} {
		if got := Scrub(keep); got != keep {
			t.Errorf("Scrub(%q) = %q", keep, got)
		}
	}
}

func TestSensitiveKey(t *testing.T) {
	for _, k := range []string{"token", "api_key", "Authorization", "session.cookie", "egress.credential", "stdin", "node_token", "preview.secret"} {
		if !sensitiveKey(k) {
			t.Errorf("%s is not secret", k)
		}
	}
	for _, k := range []string{"safepit.key.id", "safepit.api_key.id", "credential.count", "credential.hosts", "safepit.sandbox.id", "egress.credential.host", "token.kind", "stdin_bytes"} {
		if sensitiveKey(k) {
			t.Errorf("%s is secret", k)
		}
	}
	if a := String("password", "x").clean(); a.v.s != redacted {
		t.Fatal(a.v.s)
	}
	long := String("k", strings.Repeat("é", maxValue)).clean()
	if len(long.v.s) > maxValue+len("…") || !strings.HasSuffix(long.v.s, "…") {
		t.Fatalf("length %d", len(long.v.s))
	}
	// A token that the cut goes through isn't one for Scrub any more: what is
	// left of it goes with the cut.
	token := "sp_" + strings.Repeat("0123456789abcdef", 4)
	cutThrough := String("k", strings.Repeat("x ", (maxValue-20)/2)+token).clean()
	if strings.Contains(cutThrough.v.s, "0123") || !strings.HasSuffix(cutThrough.v.s, " …") {
		t.Fatalf("the rest of the token is kept: …%s", cutThrough.v.s[len(cutThrough.v.s)-30:])
	}
}

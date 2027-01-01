package telemetry

import (
	"regexp"
	"strings"
)

// What is sent never names a secret: the code only gives ids, names, sizes,
// codes and durations (docs/METRICS.md, "What is never sent"). This file is the
// net under that rule, for the texts that come from elsewhere: error messages
// and log lines.

const redacted = "[redacted]"

// sensitiveWords make an attribute's value secret by its key alone, unless the
// key ends in one of safeSuffixes: an id, a count or a name says nothing of it.
var (
	sensitiveWords = []string{"token", "secret", "password", "passwd", "authorization", "cookie", "credential", "apikey", "api_key", "private_key", "privatekey", "signature", "session_key", "stdin", "stdout", "stderr"}
	safeSuffixes   = []string{".id", "_id", ".ids", ".count", "_count", ".name", ".names", ".kind", ".prefix", ".bytes", "_bytes", ".size", ".host", ".hosts", ".type", ".keys", ".length"}
)

func sensitiveKey(key string) bool {
	k := strings.ToLower(key)
	for _, s := range safeSuffixes {
		if strings.HasSuffix(k, s) {
			return false
		}
	}
	for _, w := range sensitiveWords {
		if strings.Contains(k, w) {
			return true
		}
	}
	return false
}

// scrubbers replace what looks like a secret in a text. Each keeps what tells
// what it was (the prefix of a token, the name of a parameter).
var scrubbers = []struct {
	re   *regexp.Regexp
	with string
}{
	// PEM private keys.
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?(-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`), redacted},
	// Authorization schemes.
	{regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)[^\s"',;]+`), "$1$2" + redacted},
	// A password in a URL.
	{regexp.MustCompile(`(://)[^/\s:@]+:[^/\s@]+@`), "$1" + redacted + "@"},
	// Parameters and pairs whose name says secret: ?token=…, password: …
	{regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:token|secret|password|passwd|pwd|api[_-]?key|access[_-]?key|signature|credential|x-amz-security-token|x-amz-signature|x-amz-credential|sig|auth)["']?\s*[=:]\s*["']?)[^\s&"',;}]+`), "$1" + redacted},
	// Safepit's own tokens and keys: sp_…, spj_…, spn_…, with or without a region.
	{regexp.MustCompile(`\b([a-z]{1,8}_)(?:[a-z0-9]{1,16}_)?[0-9a-f]{32,}\b`), "$1" + redacted},
	// JSON web tokens.
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]*`), redacted},
	// Keys of well-known services.
	{regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_-]{16,}|sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|npm_[A-Za-z0-9]{30,}|pypi-[A-Za-z0-9_-]{30,})`), redacted},
}

// highEntropy finds long runs of characters that tokens are made of. scrub keeps
// those that are plainly not random: all letters, or all of one case.
var highEntropy = regexp.MustCompile(`[A-Za-z0-9+/_=-]{32,}`)

// Scrub returns s without what looks like a secret.
func Scrub(s string) string {
	if !suspect(s) {
		return s
	}
	for _, sc := range scrubbers {
		s = sc.re.ReplaceAllString(s, sc.with)
	}
	return highEntropy.ReplaceAllStringFunc(s, func(m string) string {
		var upper, lower, digit bool
		for _, c := range m {
			switch {
			case c >= 'A' && c <= 'Z':
				upper = true
			case c >= 'a' && c <= 'z':
				lower = true
			case c >= '0' && c <= '9':
				digit = true
			}
		}
		// Hex of 40 or more (a key, a digest) and mixed case with digits.
		hex := !upper && lower && digit && strings.Trim(m, "0123456789abcdef") == "" && len(m) >= 40
		if hex || upper && lower && digit {
			return redacted
		}
		return m
	})
}

// suspect is false for a text that none of the scrubbers can match, which is
// most of them (routes, ids, names, numbers), without running the regexps:
// each one needs one of these characters or words, or a run of 16 characters
// of a token.
func suspect(s string) bool {
	if len(s) < 5 {
		return false
	}
	if strings.ContainsAny(s, "=:@") || strings.Contains(s, "-----BEGIN") || strings.Contains(s, "eyJ") || containsFold(s, "bearer") || containsFold(s, "basic") {
		return true
	}
	run := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case tokenChar(c) && c != '.':
			if run++; run >= 16 {
				return true
			}
		default:
			run = 0
		}
	}
	return false
}

// containsFold is strings.Contains, for an ASCII word in lower case, whatever
// the case of s.
func containsFold(s, word string) bool {
	for i := 0; i+len(word) <= len(s); i++ {
		j := 0
		for ; j < len(word); j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != word[j] {
				break
			}
		}
		if j == len(word) {
			return true
		}
	}
	return false
}

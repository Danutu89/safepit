package client

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func FuzzNormalizeURL(f *testing.F) {
	for _, s := range []string{
		"", "localhost:9000/", "HTTP://Example.COM:8080///", "https://h/api/", "http://h/a%3Fb", "http://h/a%2Fb/",
		"http://user:pw@h", "user:pw@h/?x=://y", "http://h?", "http://h#", "http://[::1]:80/", "http://[fe80::1%25en0]/",
		"http://h/\x1b[31m", "http://h:99999999", "http://h/ü", "http://:80", "//u:p@h",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		base, err := NormalizeURL(raw)
		if err != nil {
			return
		}
		again, err := NormalizeURL(base)
		if err != nil || again != base {
			t.Fatalf("NormalizeURL(%q) = %q, and that again %q, %v", raw, base, again, err)
		}
		text := strings.TrimSpace(raw)
		if text == "" {
			text = DefaultBaseURL
		}
		text = withScheme(text)
		in, err := url.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		out, err := url.Parse(base)
		if err != nil {
			t.Fatalf("%q -> %q: %v", raw, base, err)
		}
		if !strings.EqualFold(in.Host, out.Host) || in.Scheme != out.Scheme || out.User != nil ||
			strings.TrimRight(in.Path, "/") != strings.TrimRight(out.Path, "/") {
			t.Fatalf("%q -> %q changes the address: %+v -> %+v", raw, base, in, out)
		}
		// What the client appends stays the path of the request.
		req, err := http.NewRequest(http.MethodGet, base+"/v1/sandboxes", nil)
		if err != nil {
			t.Fatalf("%q -> %q: %v", raw, base, err)
		}
		if req.URL.RawQuery != "" || req.URL.Fragment != "" || !strings.HasSuffix(req.URL.Path, "/v1/sandboxes") {
			t.Fatalf("%q -> %q: the request goes to %+v", raw, base, req.URL)
		}
	})
}

// Whatever surrounds them, a user and password in a URL never reach an error.
func FuzzNormalizeURLHidesCredentials(f *testing.F) {
	f.Add("http://", "@h", "")
	f.Add("", "@h", "/?x=://y")
	f.Add("ftp://", "@h", "#://")
	f.Add("//", "@", "@h")
	f.Add("http://", "@h:bad", "")
	f.Fuzz(func(t *testing.T, before, after, tail string) {
		const secret = "s3cretpassw0rd"
		// Only what stands before the host is a credential.
		if strings.ContainsAny(before, "?#") || !strings.HasPrefix(after, "@") || strings.ContainsAny(before+after, " \t\r\n") {
			return
		}
		if _, authority, _ := strings.Cut(withScheme(before+"user"), "://"); strings.Contains(authority, "/") {
			return
		}
		raw := before + "user:" + secret + after + tail
		base, err := NormalizeURL(raw)
		if err == nil {
			t.Fatalf("NormalizeURL(%q) = %q, want an error", raw, base)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("NormalizeURL(%q): the error shows the password: %v", raw, err)
		}
	})
}

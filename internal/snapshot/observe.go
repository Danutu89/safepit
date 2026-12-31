package snapshot

import "net/http"

// WrapTransport has every request of s go through what wrap returns. Nothing may
// use s yet.
func (s *S3) WrapTransport(wrap func(http.RoundTripper) http.RoundTripper) {
	s.client.Transport = wrap(s.client.Transport)
}

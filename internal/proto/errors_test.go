package proto

import "testing"

func TestParseError(t *testing.T) {
	for body, want := range map[string]ErrorDetail{
		`{"error":"no"}`: {Message: "no"},
		`{"error":"no","code":"c","retryable":true,"retry_after_sec":3}`:             {Code: "c", Message: "no", Retryable: true, RetryAfterSec: 3},
		`{"error":{"code":"c","message":"no","retryable":true,"retry_after_sec":3}}`: {Code: "c", Message: "no", Retryable: true, RetryAfterSec: 3},
		`{"error":{"message":"no"},"code":"of another"}`:                             {Message: "no"},
		`{"error":"no","code":7}`:                                                    {Message: "no"},
	} {
		if got, ok := ParseError([]byte(body)); !ok || got != want {
			t.Errorf("%s: %+v %v, want %+v", body, got, ok, want)
		}
	}
	for _, body := range []string{"", "null", "x", "[]", "{}", `{"error":""}`, `{"error":null}`, `{"error":7}`, `{"error":{}}`, `{"error":["a"]}`, `{"message":"no"}`} {
		if got, ok := ParseError([]byte(body)); ok {
			t.Errorf("%q: %+v", body, got)
		}
	}
}

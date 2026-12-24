package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// roundTripFunc answers requests without a network.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeResponse(r *http.Request, status int, header http.Header, body io.Reader) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode: status, Status: strconv.Itoa(status),
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: header, Body: io.NopCloser(body), ContentLength: -1, Request: r,
	}
}

func fakeClient(t testing.TB, base string, rt roundTripFunc) *Client {
	t.Helper()
	c, err := New(Config{BaseURL: base, APIKey: testKey, HTTPClient: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}
	c.sleep = func(context.Context, time.Duration) error { return nil }
	return c
}

// eachCall runs every kind of call the client has.
func eachCall(c *Client, id string, fn func(method string, err error)) {
	ctx := context.Background()
	_, err := c.ListSandboxes(ctx)
	fn(http.MethodGet, err)
	_, err = c.CreateSandbox(ctx, proto.CreateSandboxRequest{Env: map[string]string{"A": bodySecret}})
	fn(http.MethodPost, err)
	_, err = c.Exec(ctx, id, proto.ExecRequest{Shell: bodySecret})
	fn(http.MethodPost, err)
	_, err = c.ExecStream(ctx, id, proto.ExecRequest{Shell: bodySecret}, nil)
	fn(http.MethodPost, err)
	_, err = c.ReadFile(ctx, id, "/f")
	fn(http.MethodGet, err)
	fn(http.MethodPut, c.WriteFile(ctx, id, "/f", []byte(bodySecret), 0o600))
	fn(http.MethodDelete, c.DeleteSandbox(ctx, id))
	_, err = c.GetEgress(ctx, id)
	fn(http.MethodGet, err)
	creds := []proto.Credential{{Domain: "a.test", Header: "H", Value: bodySecret}}
	fn(http.MethodPut, c.SetEgress(ctx, id, proto.EgressPolicy{Credentials: creds}))
	_, err = c.PatchEgress(ctx, id, proto.EgressPatch{Credentials: &creds})
	fn(http.MethodPatch, err)
}

const bodySecret = "body-secret-value"

// However a gateway redirects, the key and request bodies stay on it and a
// write that was not performed is an error.
func FuzzRedirects(f *testing.F) {
	for _, loc := range []string{
		"http://evil.test/", "//evil.test/x", "https://gw.test/x", "http://GW.test:80/x", "/v1/other", "?a=1", "", "http://[::1", "ftp://gw.test/",
		"http://gw.test@evil.test/", "http://evil.test/" + testKey, "http://" + testKey + "@evil.test/", "http://" + testKey + ".evil.test/", ":" + testKey, "http://gw.test:bad" + testKey + "/",
		"javascript:alert(1)", "\\\\evil.test\\x", "http://gw.test\\@evil.test/",
	} {
		for _, status := range []int{301, 302, 303, 307, 308} {
			f.Add(status, loc)
		}
	}
	f.Fuzz(func(t *testing.T, status int, loc string) {
		if status < 300 || status > 399 || strings.ContainsAny(loc, "\r\n\x00") {
			return
		}
		var method string
		redirected, performed := false, false
		c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
			var body []byte
			if r.Body != nil {
				body, _ = io.ReadAll(r.Body)
			}
			sameHost := strings.EqualFold(r.URL.Host, "gw.test") && (r.URL.Scheme == "http" || r.URL.Scheme == "https")
			if !sameHost && (strings.Contains(fmt.Sprint(r.Header), testKey) || bytes.Contains(body, []byte(bodySecret))) {
				t.Fatalf("%s: key or body sent to %s", method, r.URL)
			}
			if redirected {
				performed = r.Method == method && sameHost
				return fakeResponse(r, 200, nil, strings.NewReader("data: {\"type\":\"exit\"}\n\n")), nil
			}
			method, redirected = r.Method, true
			return fakeResponse(r, status, http.Header{"Location": {loc}}, strings.NewReader("")), nil
		})
		eachCall(c, "sb1", func(m string, err error) {
			if err != nil && strings.Contains(err.Error(), testKey) {
				t.Fatalf("%s: the error shows the key: %v", m, err)
			}
			if err == nil && m != http.MethodGet && !performed {
				t.Fatalf("%s: redirect %d to %q was reported as success", m, status, loc)
			}
			redirected, performed = false, false
		})
	})
}

// jsonASCII is an ASCII character written as an escape in JSON.
var jsonASCII = regexp.MustCompile(`\\u00[0-7][0-9a-fA-F]`)

// A hostile body never gets the key into an error, wherever it repeats it, and
// is never read without a limit.
func FuzzHostileBody(f *testing.F) {
	key := []byte(testKey)
	for _, status := range []int{200, 204, 400, 401, 404, 413, 429, 500} {
		for _, body := range [][]byte{
			key, []byte(`{"error":"` + testKey + `"}`), []byte("data: " + testKey + "\n\n"), []byte("data: {\"type\":\"" + testKey + "\"}\n\n"),
			[]byte(`{"error":"\u0073bx_test_secret_key_123"}`), []byte("{}"), []byte("null"), []byte("[]"), []byte(`{"exit_code":"` + testKey + `"}`),
			[]byte(`{"created_at":"` + testKey + `"}`), []byte(`{"exit_code":0} trailing`), {0xff, 0xfe}, nil,
		} {
			f.Add(status, body, uint32(0))
		}
	}
	f.Add(500, key, uint32(64<<10-20))
	f.Add(500, key, uint32(64<<10+5))
	f.Add(500, []byte(`{"error":"`+testKey+`"}`), uint32(64<<10-20))
	f.Fuzz(func(t *testing.T, status int, body []byte, pad uint32) {
		if status < 200 || status > 599 || status/100 == 3 {
			return
		}
		padding := bytes.Repeat([]byte(" "), int(pad%(70<<10)))
		c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
			return fakeResponse(r, status, nil, io.MultiReader(bytes.NewReader(padding), bytes.NewReader(body))), nil
		})
		eachCall(c, "sb1", func(m string, err error) {
			if status/100 != 2 && err == nil {
				t.Fatalf("%s: status %d gave no error", m, status)
			}
			if err != nil {
				// Half of the key is as bad as all of it, unless the server wrote
				// that half on its own, beside the whole key.
				half := testKey[:len(testKey)/2]
				own := jsonASCII.ReplaceAllFunc(body, func(m []byte) []byte {
					c, _ := strconv.ParseUint(string(m[2:]), 16, 8)
					return []byte{byte(c)}
				})
				if strings.Contains(err.Error(), half) && !bytes.Contains(bytes.ReplaceAll(own, key, nil), []byte(half)) {
					t.Fatalf("%s: status %d: the error shows the key: %v", m, status, err)
				}
				if strings.Contains(err.Error(), testKey) {
					t.Fatalf("%s: status %d: the error shows the key: %v", m, status, err)
				}
			}
		})
	})
}

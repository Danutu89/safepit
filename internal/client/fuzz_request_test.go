package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Danutu89/safepit/internal/proto"
)

// Any id and path reach the server as they were given.
func FuzzRequestTarget(f *testing.F) {
	for _, s := range []string{"sb1", "", ".", "..", "a/b", "../x", "%2e%2e", "a?b#c", "é\x00\n", "\xff", " ", "a+b&c=d;e"} {
		f.Add(s, s)
	}
	f.Fuzz(func(t *testing.T, id, path string) {
		var got []*url.URL
		c := fakeClient(t, "http://gw.test/base", func(r *http.Request) (*http.Response, error) {
			// Parsed again, as the server does.
			u, err := url.ParseRequestURI(r.URL.RequestURI())
			if err != nil {
				t.Fatalf("id %q path %q: %v", id, path, err)
			}
			got = append(got, u)
			return fakeResponse(r, 200, nil, strings.NewReader("{}")), nil
		})
		ctx := context.Background()
		_, readErr := c.ReadFile(ctx, id, path)
		delErr := c.DeleteSandbox(ctx, id)
		if id == "" || id == "." || id == ".." {
			// These name another resource once the server cleans the path.
			if readErr == nil || delErr == nil || len(got) != 0 {
				t.Fatalf("id %q was sent: %v", id, got)
			}
			return
		}
		if readErr != nil || delErr != nil || len(got) != 2 {
			t.Fatalf("id %q path %q: %v %v", id, path, readErr, delErr)
		}
		wantPrefix := "/base/v1/sandboxes/" + url.PathEscape(id)
		if got[0].EscapedPath() != wantPrefix+"/files" || got[1].EscapedPath() != wantPrefix || got[1].RawQuery != "" {
			t.Fatalf("id %q: requests go to %v", id, got)
		}
		q, err := url.ParseQuery(got[0].RawQuery)
		if err != nil || len(q) != 1 || len(q["path"]) != 1 || q.Get("path") != path {
			t.Fatalf("path %q arrives as %v, %v", path, q, err)
		}
	})
}

// JSON cannot carry bytes that are not UTF-8: a command must arrive as given
// or be refused, never run changed.
func FuzzExecRequest(f *testing.F) {
	f.Add("echo", "a b", "K", "v", "/tmp", []byte("in\x00"))
	f.Add("x\xff", "", "", "", "", []byte{0xff})
	f.Add("\u2028<&>", "\\\"", "é", "\x00", ".", []byte(nil))
	f.Fuzz(func(t *testing.T, a, b, k, v, cwd string, stdin []byte) {
		req := proto.ExecRequest{Cmd: []string{a, b}, Env: map[string]string{k: v}, Cwd: cwd, Stdin: string(stdin)}
		body, err := marshalExec(req)
		valid := utf8.ValidString(a) && utf8.ValidString(b) && utf8.ValidString(k) && utf8.ValidString(v) && utf8.ValidString(cwd) && utf8.Valid(stdin)
		if !valid {
			c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
				return fakeResponse(r, 200, nil, strings.NewReader(`{"id":"sb1"}`)), nil
			})
			if _, cerr := c.CreateSandbox(context.Background(), proto.CreateSandboxRequest{Env: map[string]string{"1" + k: v, "2" + a: b, "3" + cwd: string(stdin)}}); cerr == nil {
				t.Fatalf("create sent text that is not UTF-8")
			}
		}
		if err != nil {
			if valid && len(a)+len(b)+len(k)+len(v)+len(cwd)+len(stdin) < MaxExecRequestBytes/6-200 {
				t.Fatalf("refused: %v", err)
			}
			return
		}
		var got proto.ExecRequest
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, req) {
			t.Fatalf("sent %+v as %+v", req, got)
		}
		create := proto.CreateSandboxRequest{Template: a, Env: map[string]string{k: v}, Metadata: map[string]string{b: cwd}}
		var sent proto.CreateSandboxRequest
		c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				t.Fatal(err)
			}
			return fakeResponse(r, 200, nil, strings.NewReader(`{"id":"sb1"}`)), nil
		})
		if _, err := c.CreateSandbox(context.Background(), create); err != nil || !reflect.DeepEqual(sent, create) {
			t.Fatalf("sent %+v as %+v, %v", create, sent, err)
		}
	})
}

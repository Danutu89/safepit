package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

// A 301/302/303 makes net/http replay a write as a GET. Following it would
// report a delete as done although nothing was deleted.
func TestRedirectNeverTurnsAWriteIntoAGet(t *testing.T) {
	ctx := context.Background()
	calls := map[string]func(*Client) error{
		"delete sandbox": func(c *Client) error { return c.DeleteSandbox(ctx, "abc") },
		"delete file":    func(c *Client) error { return c.DeleteFile(ctx, "abc", "/f") },
		"write file":     func(c *Client) error { return c.WriteFile(ctx, "abc", "/f", []byte("x"), 0) },
		"create": func(c *Client) error {
			_, err := c.CreateSandbox(ctx, proto.CreateSandboxRequest{})
			return err
		},
	}
	for _, status := range []int{301, 302, 303} {
		for name, call := range calls {
			t.Run(fmt.Sprintf("%d %s", status, name), func(t *testing.T) {
				var followed atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, "/moved") {
						followed.Add(1)
						fmt.Fprint(w, `{"id":"abc","state":"running"}`)
						return
					}
					w.Header().Set("Location", "/moved"+r.URL.Path)
					w.WriteHeader(status)
				}))
				defer srv.Close()
				err := call(newTestClient(t, srv.URL, nil))
				if err == nil || !strings.Contains(err.Error(), "redirect") {
					t.Errorf("want a redirect error, got %v", err)
				}
				if n := followed.Load(); n != 0 {
					t.Errorf("redirect followed %d times", n)
				}
			})
		}
	}
}

// 307/308 keep the method and body, so they are safe on the same gateway but
// would hand the request body to another one.
func TestRedirectKeepsWritesOnTheConfiguredGateway(t *testing.T) {
	var gotMethod, gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/moved") {
			http.Redirect(w, r, "/moved"+r.URL.Path, http.StatusPermanentRedirect)
			return
		}
		gotMethod.Store(r.Method)
		gotAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	if err := newTestClient(t, srv.URL, nil).DeleteSandbox(context.Background(), "abc"); err != nil {
		t.Fatal(err)
	}
	if gotMethod.Load() != "DELETE" || gotAuth.Load() == "" {
		t.Fatalf("same-host 308: method=%v, key sent=%v", gotMethod.Load(), gotAuth.Load() != "")
	}

	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
	}))
	defer other.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusTemporaryRedirect)
	}))
	defer first.Close()
	err := newTestClient(t, first.URL, nil).WriteFile(context.Background(), "abc", "/f", []byte("private"), 0)
	if err == nil || !strings.Contains(err.Error(), "redirect") || otherHits.Load() != 0 {
		t.Fatalf("cross-host 307: err=%v, other host hits=%d", err, otherHits.Load())
	}
}

func TestRedirectLoopIsBounded(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) > 50 {
			w.WriteHeader(500)
			return
		}
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	_, err := newTestClient(t, srv.URL, nil).GetSandbox(context.Background(), "abc")
	if err == nil || !strings.Contains(err.Error(), "10 redirects") || hits.Load() > 11 {
		t.Fatalf("err=%v after %d requests", err, hits.Load())
	}
}

func TestRedirectKeyFollowsOnlyTheConfiguredOrigin(t *testing.T) {
	for _, tc := range []struct {
		base, to string
		keep     bool
	}{
		{"https://gw.example", "https://gw.example/x", true},
		{"http://gw.example", "https://gw.example/x", true}, // upgrade
		{"https://gw.example", "http://gw.example/x", false},
		{"https://gw.example", "https://evil.example/x", false},
		{"https://gw.example", "https://gw.example:8443/x", false},
	} {
		c := newTestClient(t, tc.base, nil)
		u, err := url.Parse(tc.to)
		if err != nil {
			t.Fatal(err)
		}
		req := &http.Request{Method: "GET", URL: u, Header: http.Header{"Authorization": {"Bearer k"}}}
		via := []*http.Request{{Method: "GET", URL: &url.URL{Scheme: "https", Host: "gw.example"}}}
		if err := c.hc.CheckRedirect(req, via); err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("Authorization") != ""; got != tc.keep {
			t.Errorf("%s -> %s: key kept=%v, want %v", tc.base, tc.to, got, tc.keep)
		}
	}
}

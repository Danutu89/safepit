package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestEgressCalls(t *testing.T) {
	ctx := context.Background()
	const answer = `{"allow_domains":["a.test"],"credentials":[{"domain":"a.test","header":"X-Key"}],"block_private":false}`
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.EscapedPath() + " " + string(b)
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		io.WriteString(w, answer)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, nil)

	open := false
	want := proto.EgressInfo{
		AllowDomains: []string{"a.test"}, BlockPrivate: &open,
		Credentials: []proto.CredentialInfo{{Domain: "a.test", Header: "X-Key"}},
	}
	info, err := c.GetEgress(ctx, "sb/1")
	if err != nil || !reflect.DeepEqual(info, want) || got != "GET /v1/sandboxes/sb%2F1/egress " {
		t.Errorf("get: %+v, %v after %q", info, err, got)
	}

	if err := c.SetEgress(ctx, "sb1", proto.EgressPolicy{AllowDomains: []string{"a.test"}, Credentials: []proto.Credential{{Domain: "a.test", Header: "H", Value: "v"}}}); err != nil {
		t.Fatal(err)
	}
	if want := `PUT /v1/sandboxes/sb1/egress {"allow_domains":["a.test"],"credentials":[{"domain":"a.test","header":"H","value":"v"}]}`; got != want {
		t.Errorf("set sent %q, want %q", got, want)
	}

	// What is not given is not sent. An empty list is sent as one, also when it
	// is a nil slice: null would leave the sandbox with the domains it has.
	var none []string
	for _, tc := range []struct {
		patch proto.EgressPatch
		body  string
	}{
		{proto.EgressPatch{AllowDomains: &[]string{"b.test"}}, `{"allow_domains":["b.test"]}`},
		{proto.EgressPatch{AllowDomains: &none}, `{"allow_domains":[]}`},
		{proto.EgressPatch{BlockPrivate: &open}, `{"block_private":false}`},
	} {
		info, err := c.PatchEgress(ctx, "sb1", tc.patch)
		if err != nil || !reflect.DeepEqual(info, want) || got != "PATCH /v1/sandboxes/sb1/egress "+tc.body {
			t.Errorf("patch %s: %+v, %v after %q", tc.body, info, err, got)
		}
	}
	if none != nil {
		t.Error("PatchEgress changed the caller's list")
	}
}

// An answer without a policy must not read as "nothing is allowed".
func TestEgressAnswerWithoutPolicy(t *testing.T) {
	for _, body := range []string{"", "{}", "null", "[]", `{"allow_domains":null}`, `{"allow_domains":[]} x`} {
		c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
			return fakeResponse(r, 200, nil, strings.NewReader(body)), nil
		})
		if info, err := c.GetEgress(context.Background(), "sb1"); err == nil {
			t.Errorf("get answer %q read as %+v", body, info)
		}
		if info, err := c.PatchEgress(context.Background(), "sb1", proto.EgressPatch{AllowDomains: &[]string{}}); err == nil {
			t.Errorf("patch answer %q read as %+v", body, info)
		}
	}
}

// encoding/json would replace what is not UTF-8, so another value would be sent.
func TestEgressRefusesInvalidText(t *testing.T) {
	ctx := context.Background()
	c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
		t.Error("the request was sent")
		return fakeResponse(r, 200, nil, strings.NewReader("{}")), nil
	})
	const bad = "secret-value\xff"
	creds := []proto.Credential{{Domain: "a.test", Header: "H", Value: bad}}
	_, createErr := c.CreateSandbox(ctx, proto.CreateSandboxRequest{Egress: &proto.EgressPolicy{Credentials: creds}})
	_, patchErr := c.PatchEgress(ctx, "sb1", proto.EgressPatch{Credentials: &creds})
	_, domainErr := c.PatchEgress(ctx, "sb1", proto.EgressPatch{AllowDomains: &[]string{bad}})
	for name, err := range map[string]error{
		"create": createErr, "patch": patchErr, "patch domain": domainErr,
		"set": c.SetEgress(ctx, "sb1", proto.EgressPolicy{Credentials: creds}),
	} {
		if err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A request without egress says nothing about it.
func TestCreateWithoutEgress(t *testing.T) {
	var body map[string]any
	c := fakeClient(t, "http://gw.test", func(r *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		return fakeResponse(r, 201, nil, strings.NewReader(`{"id":"sb1"}`)), nil
	})
	if _, err := c.CreateSandbox(context.Background(), proto.CreateSandboxRequest{Template: "base"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["egress"]; ok {
		t.Errorf("sent %v", body)
	}
}

package client

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestListSandboxPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sandboxes" {
			t.Errorf("path %s", r.URL.Path)
		}
		switch r.URL.RawQuery {
		case "limit=2":
			w.Header().Set(proto.HeaderNextCursor, "a+b")
			w.Write([]byte(`[{"id":"sb1"},{"id":"sb2"}]`))
		case "cursor=a%2Bb&limit=2":
			w.Write([]byte(`[{"id":"sb3"}]`))
		default:
			t.Errorf("query %s", r.URL.RawQuery)
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, nil)
	list, next, err := c.ListSandboxPage(t.Context(), 2, "")
	if err != nil || len(list) != 2 || next != "a+b" {
		t.Fatalf("%+v, next %q, %v", list, next, err)
	}
	list, next, err = c.ListSandboxPage(t.Context(), 2, next)
	if err != nil || len(list) != 1 || list[0].ID != "sb3" || next != "" {
		t.Fatalf("%+v, next %q, %v", list, next, err)
	}
}

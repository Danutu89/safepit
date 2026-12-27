package gateway

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func (s *testServer) listIDs(owner, query string) (ids []string, next string) {
	s.t.Helper()
	w := s.call(s.t.Context(), owner, "GET", "/v1/sandboxes"+query, "")
	var list []proto.Sandbox
	if err := json.Unmarshal(w.Body.Bytes(), &list); w.Code != http.StatusOK || err != nil || list == nil {
		s.t.Fatalf("GET %s: %d %.200s", query, w.Code, w.Body)
	}
	for _, sb := range list {
		ids = append(ids, sb.ID)
	}
	return ids, w.Header().Get(proto.HeaderNextCursor)
}

func TestListInPages(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	base := time.Now().Add(-time.Hour)
	var mine []string
	for i := range 150 {
		sb := store.Sandbox{ID: fmt.Sprintf("sb%03d", i), OwnerID: "a", TemplateID: "base", State: proto.StateRunning, CreatedAt: base.Add(time.Duration(i/4) * time.Second)}
		mine = append(mine, sb.ID)
		other := sb
		other.ID, other.OwnerID = "other"+sb.ID, "b"
		for _, sb := range []store.Sandbox{sb, other} {
			if err := s.cfg.Store.CreateSandbox(t.Context(), sb); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Who does not ask for pages gets all of them, and is not told of any.
	for _, query := range []string{"", "?note=limit"} {
		if ids, next := s.listIDs("a", query); !slices.Equal(ids, mine) || next != "" {
			t.Errorf("GET %s: %d sandboxes, next %q", query, len(ids), next)
		}
	}
	for query, size := range map[string]int{"?limit=7": 7, "?limit=50": 50, "?limit=150": 150, "?limit=1000": 1000, "?limit=": 100, "?cursor=": 100} {
		var all []string
		for next, first := "", true; first || next != ""; first = false {
			q := query
			if next != "" {
				q += "&cursor=" + url.QueryEscape(next)
				if query == "?cursor=" {
					q = "?cursor=" + url.QueryEscape(next)
				}
			}
			var ids []string
			if ids, next = s.listIDs("a", q); next != "" && len(ids) != size || len(ids) == 0 || len(ids) > size {
				t.Fatalf("GET %s: %d sandboxes, next %q", q, len(ids), next)
			}
			all = append(all, ids...)
		}
		if !slices.Equal(all, mine) {
			t.Errorf("the pages of %s have %d sandboxes, want %d in the same order", query, len(all), len(mine))
		}
	}

	// A cursor of somebody else says where to go on, not in whose list.
	_, next := s.listIDs("b", "?limit=10")
	if ids, _ := s.listIDs("a", "?limit=3&cursor="+next); !slices.Equal(ids, []string{"sb008", "sb009", "sb010"}) {
		t.Errorf("with the cursor of another owner: %v", ids)
	}
	if ids, next := s.listIDs("b", "?limit=1000"); len(ids) != 150 || next != "" {
		t.Errorf("the other owner has %d, next %q", len(ids), next)
	}

	raw := func(v string) string { return base64.RawURLEncoding.EncodeToString([]byte(v)) }
	for _, query := range []string{
		"limit=0", "limit=-1", "limit=1001", "limit=x", "limit=1.5", "limit=99999999999999999999",
		"cursor=*", "cursor=" + raw("1"), "cursor=" + raw("1."), "cursor=" + raw("x.sb1"),
		"cursor=" + raw("1.a\x00"), "cursor=" + raw("1.\xff"), "cursor=" + raw("99999999999999999999.a"),
	} {
		if w := s.call(t.Context(), "a", "GET", "/v1/sandboxes?"+query, ""); w.Code != http.StatusBadRequest {
			t.Errorf("GET ?%s: %d %.200s", query, w.Code, w.Body)
		}
	}
}

// A key with a policy sees only what it made, in full pages.
func TestListInPagesWithARestrictedKey(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	id := s.keyID("a")
	base := time.Now().Add(-time.Hour)
	var mine []string
	for i := range 20 {
		sb := store.Sandbox{ID: fmt.Sprintf("sb%02d", i), OwnerID: "a", APIKeyID: "another", TemplateID: "base", State: proto.StateRunning, CreatedAt: base.Add(time.Duration(i) * time.Second)}
		if i%4 == 3 {
			sb.APIKeyID = id
			mine = append(mine, sb.ID)
		}
		if err := s.cfg.Store.CreateSandbox(t.Context(), sb); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.cfg.Store.SetAPIKeyPolicy(t.Context(), id, `{"max_concurrent":50}`); err != nil {
		t.Fatal(err)
	}
	first, next := s.listIDs("a", "?limit=3")
	rest, last := s.listIDs("a", "?limit=3&cursor="+next)
	if !slices.Equal(first, mine[:3]) || !slices.Equal(rest, mine[3:]) || last != "" {
		t.Errorf("pages %v and %v, next %q, want %v", first, rest, last, mine)
	}
}

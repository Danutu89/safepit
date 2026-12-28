package node

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func getBlocked(t *testing.T, n *Node, id, query string) (int, []proto.BlockedHost) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), "GET", "/internal/v1/sandboxes/"+id+"/egress/blocked"+query, nil)
	r.Header.Set(proto.HeaderNodeToken, "tok")
	w := httptest.NewRecorder()
	n.Handler().ServeHTTP(w, r)
	var list []proto.BlockedHost
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
			t.Fatalf("%s: %v", w.Body, err)
		}
	}
	return w.Code, list
}

// What the proxy of a sandbox refused is asked for like its history: it wakes
// nothing and is not activity.
func TestEgressBlocked(t *testing.T) {
	n, _ := newHistoryNode(t, Config{})
	if code, list := getBlocked(t, n, "sb1", ""); code != http.StatusOK || list == nil || len(list) != 0 {
		t.Fatalf("nothing blocked: %d %v", code, list)
	}
	e, _ := n.get("sb1")
	e.proxy.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "http://pypi.org/simple/", nil))
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	last := e.lastActive.Load()
	for _, q := range []string{"", "?within_ms=60000", "?within_ms=0"} {
		code, list := getBlocked(t, n, "sb1", q)
		if code != http.StatusOK || len(list) != 1 || list[0].Host != "pypi.org" || list[0].Port != 80 || list[0].Count != 1 {
			t.Fatalf("%q: %d %+v", q, code, list)
		}
	}
	if e.lastActive.Load() != last {
		t.Error("asking was activity")
	}
	wantState(t, n, "sb1", proto.StatePaused)
	for _, q := range []string{"?within_ms=-1", "?within_ms=x", "?within_ms=1e3"} {
		if code, _ := getBlocked(t, n, "sb1", q); code != http.StatusBadRequest {
			t.Errorf("%q: %d", q, code)
		}
	}
	if code, _ := getBlocked(t, n, "nope", ""); code != http.StatusNotFound {
		t.Errorf("another sandbox: %d", code)
	}
}

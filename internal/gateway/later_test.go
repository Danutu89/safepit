package gateway

import (
	"net/http"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// A database that is away for longer than a request waits for it costs neither
// a usage event nor the end of a create that failed.
func TestWhatIsStoredLater(t *testing.T) {
	st := newBadStore()
	s := newTestServer(t, st, nil)
	node := &vmNode{vms: map[string]bool{}}
	s.addNode(node)
	if err := st.UpsertTemplate(t.Context(), store.Template{ID: "base"}); err != nil {
		t.Fatal(err)
	}
	eventually := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("never: " + what)
			}
		}
	}

	st.breaks("AppendUsage", 1)
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{"template":"base"}`); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if use, _ := st.ListUsage(t.Context(), ""); len(use) != 0 {
		t.Fatalf("stored by a store that is away: %+v", use)
	}
	st.mend()
	eventually("the usage event", func() bool {
		use, _ := st.ListUsage(t.Context(), "")
		return len(use) == 1 && use[0].Kind == "create"
	})

	// Neither that it runs nor that it failed can be stored.
	st.breaks("UpdateSandbox", 1)
	st.breaks("DeleteSandbox", 1)
	if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{"template":"base"}`); rec.Code < 500 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	st.mend()
	eventually("the end of the failed create", func() bool {
		s.reapExpired(time.Now())
		list, err := st.ListSandboxes(t.Context(), "")
		return err == nil && len(list) == 1 && node.running() == 1
	})
}

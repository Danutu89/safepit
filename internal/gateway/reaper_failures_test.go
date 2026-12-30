package gateway

import (
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A sandbox is on record for as long as its node may have it. Whatever fails on
// the way, deleting it again ends well.
func TestDeleteThatFails(t *testing.T) {
	for _, tc := range []struct {
		method string
		code   int
		onNode int // sandboxes left there after the failure
	}{{"GetSandbox", 503, 1}, {"AcquireLease", 500, 1}, {"DeleteSandbox", 500, 0}} {
		st := newBadStore()
		s, node := snapServer(t, st)
		id := s.make("a", `{}`)
		st.breaks(tc.method, 1)
		s.wantFailure(tc.code, "a", "DELETE", "/v1/sandboxes/"+id, "")
		st.only(t, tc.method, id)
		if _, n := node.has(); n != tc.onNode {
			t.Errorf("without %s: %d sandboxes on the node, want %d", tc.method, n, tc.onNode)
		}
		st.mend()
		s.want(204, "a", "DELETE", "/v1/sandboxes/"+id, "")
		st.only(t, "deleted")
		if _, n := node.has(); n != 0 {
			t.Errorf("without %s: %d sandboxes on the node after the second try", tc.method, n)
		}
	}
}

// The record, the usage and the mark of a deletion end together: all of them
// or none. When somebody else deletes the record meanwhile, the mark goes too,
// and what is used counts once.
func TestDeleteEndsTheMarkAndCountsOnce(t *testing.T) {
	st := newBadStore()
	s, _ := snapServer(t, st)
	id := s.make("a", `{}`)
	want := func(when string, marked bool, destroyed int) {
		t.Helper()
		free, err := st.AcquireLease(t.Context(), destroyMark(id), "test", time.Nanosecond, time.Now())
		if err != nil || free == marked {
			t.Errorf("%s: the mark is free: %v, %v", when, free, err)
		}
		l, err := st.ListUsage(t.Context(), id)
		n := 0
		for _, e := range l {
			if e.Kind == "destroy" {
				n++
			}
		}
		if err != nil || n != destroyed {
			t.Errorf("%s: %d destroys counted, want %d: %v", when, n, destroyed, err)
		}
	}
	st.breaks("DeleteSandbox", 1)
	s.wantFailure(500, "a", "DELETE", "/v1/sandboxes/"+id, "")
	want("the record can't be deleted", true, 0)
	st.on("DeleteSandbox", func(int) error { return store.ErrNotFound }) // another replica was first
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+id, "")
	want("already deleted", false, 0)
	st.mend()
	s.want(204, "a", "DELETE", "/v1/sandboxes/"+id, "")
	want("deleted", false, 1)
}

// The reaper finds later what it couldn't list now.
func TestReaperWithoutTheStore(t *testing.T) {
	st := newBadStore()
	s, node := snapServer(t, st)
	id := s.make("a", `{"timeout_sec":3600}`)
	late := time.Now().Add(2 * time.Hour)
	st.breaks("ListSandboxes", 1)
	s.reapExpired(late)
	st.mend()
	st.only(t, "not listed", id)
	s.reapExpired(time.Now())
	st.only(t, "not expired", id)
	s.reapExpired(late)
	st.only(t, "expired")
	if _, n := node.has(); n != 0 {
		t.Errorf("%d sandboxes on the node", n)
	}
}

// A create that fails before its node is asked leaves nothing.
func TestCreateThatFails(t *testing.T) {
	st := newBadStore()
	s, node := snapServer(t, st)
	for _, method := range []string{"GetTemplate", "ListNodes", "CreateSandbox"} {
		st.breaks(method, 1)
		s.wantFailure(500, "a", "POST", "/v1/sandboxes", `{}`)
		st.mend()
		st.only(t, method)
		if _, n := node.has(); n != 0 {
			t.Errorf("without %s: %d sandboxes on the node", method, n)
		}
	}
	s.want(400, "a", "POST", "/v1/sandboxes", `{"template":"\u0000"}`)
	if sb := decode[proto.Sandbox](t, s.want(201, "a", "POST", "/v1/sandboxes", `{}`)); sb.State != proto.StateRunning {
		t.Errorf("%+v", sb)
	}
}

// Without its nodes the list of templates is still the list, only without what
// is installed.
func TestTemplatesWithoutTheNodes(t *testing.T) {
	st := newBadStore()
	s, _ := snapServer(t, st)
	st.breaks("ListNodes", 1)
	l := decode[[]proto.TemplateInfo](t, s.want(200, "a", "GET", "/v1/templates", ""))
	if len(l) == 0 {
		t.Fatal("no templates")
	}
	for _, tm := range l {
		if tm.Installed != nil {
			t.Errorf("%s: installed is %v though nobody was asked", tm.ID, *tm.Installed)
		}
	}
}

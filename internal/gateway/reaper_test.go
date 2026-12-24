package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

func TestReaperRetriesWhenNodeDisconnected(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	s, err := New(Config{
		Store:          st,
		ReaperInterval: -1, // drive reapExpired directly
		PreviewSecret:  "test-secret",
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	exp := time.Now().UTC().Add(-time.Minute)
	sb := store.Sandbox{
		ID: "sbexp", OwnerID: "o1", TemplateID: "base", NodeID: "n1",
		Runtime: "local", State: proto.StateRunning, ExpiresAt: &exp,
	}
	if err := st.CreateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}

	// Node is disconnected: the record must stay untouched and no destroy
	// usage event may be written.
	s.reapExpired(time.Now())
	got, err := st.GetSandbox(ctx, "sbexp")
	if err != nil || got.State != proto.StateRunning {
		t.Fatalf("expired sandbox changed while node offline: %+v %v", got, err)
	}
	if usage, _ := st.ListUsage(ctx, "sbexp"); len(usage) != 0 {
		t.Fatalf("usage written while node offline: %+v", usage)
	}

	// Node comes back: the next tick destroys it through the node.
	deleted := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/internal/v1/sandboxes/sbexp":
			writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: "sbexp", State: proto.StateRunning})
		case r.Method == http.MethodDelete && r.URL.Path == "/internal/v1/sandboxes/sbexp":
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	s.nodes.put(newNodeConn("n1", "tok", ts.URL))

	s.reapExpired(time.Now())
	if _, err := st.GetSandbox(ctx, "sbexp"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired sandbox not reaped after node came back: %v", err)
	}
	if !deleted {
		t.Fatal("node destroy was not called")
	}
	usage, _ := st.ListUsage(ctx, "sbexp")
	foundDestroy := false
	for _, u := range usage {
		if u.Kind == "destroy" {
			foundDestroy = true
		}
	}
	if !foundDestroy {
		t.Fatalf("destroy usage event missing: %+v", usage)
	}
}

package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// noUsage refuses every usage event. It also refuses what a cancelled request
// asks of it, as a database does.
type noUsage struct {
	*store.Memory
	broken bool
}

func (n *noUsage) AppendUsage(ctx context.Context, ev store.UsageEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if n.broken {
		return errors.New("disk full")
	}
	return n.Memory.AppendUsage(ctx, ev)
}

// A usage event that cannot be written does not undo what it counts, but it
// leaves a trace: which sandbox, whose and what was not counted.
func TestLostUsageIsLogged(t *testing.T) {
	st := &noUsage{Memory: store.NewMemory(), broken: true}
	log := &syncBuffer{}
	s := newTestServer(t, st, func(c *Config) { c.Logger = slog.New(slog.NewTextHandler(log, nil)) })
	if err := st.UpsertTemplate(t.Context(), store.Template{ID: "base"}); err != nil {
		t.Fatal(err)
	}
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, proto.NodeSandbox{EgressBytesIn: 3, EgressBytesOut: 4})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	s.addSandbox("sb1", "a")

	if rec := s.call(t.Context(), "a", http.MethodDelete, "/v1/sandboxes/sb1", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s, want 204", rec.Code, rec.Body)
	}
	got := log.take()
	for _, kind := range []string{"kind=destroy", "kind=egress_bytes quantity=7"} {
		found := false
		for _, line := range strings.Split(got, "\n") {
			found = found || strings.Contains(line, kind) && strings.Contains(line, "sandbox=sb1") &&
				strings.Contains(line, "owner=a") && strings.Contains(line, "disk full")
		}
		if !found {
			t.Errorf("no log line with %q, the sandbox, its owner and the cause in:\n%s", kind, got)
		}
	}
}

// The event is written even when the client has already gone: what it counts
// has happened.
func TestUsageOutlivesTheRequest(t *testing.T) {
	st := &noUsage{Memory: store.NewMemory()}
	s := newTestServer(t, st, nil)
	s.addSandbox("sb1", "a")
	sb, err := st.GetSandbox(t.Context(), "sb1")
	if err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	s.usage(gone, sb, "exec")
	if got := s.usageKinds("sb1"); len(got) != 1 || got[0] != "exec" {
		t.Fatalf("usage %v, want [exec]", got)
	}
}

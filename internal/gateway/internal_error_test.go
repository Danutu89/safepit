package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// brokenStore finds things but cannot list or write sandboxes.
type brokenStore struct{ *store.Memory }

var errDisk = errors.New("write /var/lib/safepit/safepit.db: no space left on device")

func (brokenStore) ListSandboxes(context.Context, string) ([]store.Sandbox, error) {
	return nil, errDisk
}

func (brokenStore) CreateSandboxWithQuota(context.Context, store.Sandbox, store.Quota) error {
	return errDisk
}

var refRE = regexp.MustCompile(`\(ref ([0-9a-f]{8,})\)`)

// What went wrong inside is the operator's business: the client gets a
// reference, and the log has the cause under it.
func TestInternalErrorStaysInTheLog(t *testing.T) {
	log := &syncBuffer{}
	s := newTestServer(t, brokenStore{store.NewMemory()}, func(c *Config) { c.Logger = slog.New(slog.NewTextHandler(log, nil)) })
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, proto.NodeSandbox{Runtime: "fake", State: proto.StateRunning})
	}))
	seen := map[string]bool{}
	for _, c := range []struct{ method, path string }{
		{"GET", "/v1/sandboxes?note=private"},
		{"GET", "/v1/sandboxes"},
		{"POST", "/v1/sandboxes"},
	} {
		log.take()
		w := s.call(t.Context(), "a", c.method, c.path, "{}")
		body, logged := w.Body.String(), log.take()
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("%s %s: %d %s", c.method, c.path, w.Code, body)
		}
		if strings.Contains(body, "/var/lib") || strings.Contains(body, "no space") {
			t.Errorf("%s %s: the answer shows the cause: %s", c.method, c.path, body)
		}
		m := refRE.FindStringSubmatch(body)
		if m == nil {
			t.Errorf("%s %s: no reference in %s", c.method, c.path, body)
			continue
		}
		if seen[m[1]] {
			t.Errorf("reference %s used twice", m[1])
		}
		seen[m[1]] = true
		for _, want := range []string{m[1], errDisk.Error(), "method=" + c.method, "path=/v1/sandboxes"} {
			if !strings.Contains(logged, want) {
				t.Errorf("%s %s: the log does not say %q: %s", c.method, c.path, want, logged)
			}
		}
		if strings.Contains(logged, "private") {
			t.Errorf("the query is in the log: %s", logged)
		}
	}

	// A client that left is not a failure to look into.
	w := httptest.NewRecorder()
	s.writeErr(w, httptest.NewRequest("GET", "/v1/sandboxes", nil), context.Canceled)
	if got := log.take(); got != "" || w.Code != http.StatusInternalServerError {
		t.Errorf("cancelled request: %d, logged %q", w.Code, got)
	}

	// The messages people act on stay as they are.
	w = httptest.NewRecorder()
	s.writeErr(w, httptest.NewRequest("GET", "/", nil), &apiError{code: http.StatusBadRequest, msg: "timeout_sec must be >= 0"})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "timeout_sec must be") {
		t.Errorf("bad request: %d %s", w.Code, w.Body)
	}
}

type cutReader struct{}

func (cutReader) Read([]byte) (int, error) {
	return 0, errors.New("read tcp 10.0.0.7:8080->10.0.0.9:5123: i/o timeout")
}

// A body that stops half way is the client's side of the connection, not an
// internal error, and shows no address either.
func TestMCPCutBody(t *testing.T) {
	s := newTestServer(t, store.NewMemory(), nil)
	s.addNode(http.NotFoundHandler())
	s.addSandbox("sb1", "a")
	req := httptest.NewRequest("POST", "http://api.test.local/mcp/sb1", io.MultiReader(strings.NewReader(`{"jsonrpc"`), cutReader{}))
	req.Header.Set("Authorization", "Bearer "+s.keys["a"])
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "10.0.0") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
}

package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// brokenRuntime fails with host details once broken is set.
type brokenRuntime struct {
	plainRuntime
	broken bool
	slow   bool // and it is the start that took too long
	noTmpl bool // the node has no such template
}

var errHost = errors.New("dial unix /var/lib/safepit/run/sb1/v.sock: connect: no such file or directory")

func (r *brokenRuntime) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	if r.slow {
		return nil, fmt.Errorf("%w; %w", &runtime.StartTimeoutError{Limit: time.Minute}, errHost)
	}
	if r.noTmpl {
		return nil, fmt.Errorf("%w: %w", &runtime.NoTemplateError{Name: spec.Template}, errHost)
	}
	if r.broken {
		return nil, errHost
	}
	return r.plainRuntime.Create(ctx, spec)
}

func (r *brokenRuntime) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	if r.broken {
		return nil, errHost
	}
	return r.plainRuntime.Dial(ctx, id, port)
}

// The gateway passes the node's answers on to the client, over REST and in
// the text of MCP tools, so the node keeps what failed on the host in its log.
func TestHostErrorStaysInTheLog(t *testing.T) {
	var log bytes.Buffer
	rt := &brokenRuntime{}
	n := New(Config{ID: "n1", Runtime: rt, Capacity: 2, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	defer n.Close()
	h := n.Handler()
	call := func(method, path, body string) (int, string, string) {
		log.Reset()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w.Code, w.Body.String(), log.String()
	}
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}

	rt.broken = true
	ref := regexp.MustCompile(`\(ref ([0-9a-f]{8,})\)`)
	for _, c := range []struct {
		name, path, body string
		code             int
	}{
		{"create", "/internal/v1/sandboxes", `{"id":"sb2"}`, http.StatusInternalServerError},
		{"exec", "/internal/v1/sandboxes/sb1/guest/v1/exec", `{"cmd":["true"]}`, http.StatusBadGateway},
		{"preview", "/internal/v1/sandboxes/sb1/preview/3000/", "", http.StatusBadGateway},
	} {
		e, _ := n.get("sb1")
		e.guestRT.CloseIdleConnections()
		code, body, logged := call("POST", c.path, c.body)
		if code != c.code {
			t.Errorf("%s: %d %s, want %d", c.name, code, body, c.code)
		}
		if strings.Contains(body, "/var/lib") {
			t.Errorf("%s: the answer shows a host path: %s", c.name, body)
		}
		m := ref.FindStringSubmatch(body)
		if m == nil {
			t.Errorf("%s: no reference in %s", c.name, body)
			continue
		}
		for _, want := range []string{m[1], "/var/lib/safepit/run/sb1/v.sock", "path=" + c.path} {
			if !strings.Contains(logged, want) {
				t.Errorf("%s: the log does not say %q: %s", c.name, want, logged)
			}
		}
	}
	rt.broken = false

	// A start that ran out of time says so, still without the host's part.
	rt.slow = true
	code, body, logged := call("POST", "/internal/v1/sandboxes", `{"id":"sb2"}`)
	if code != http.StatusGatewayTimeout || !strings.Contains(body, "did not start within 1m0s") || strings.Contains(body, "/var/lib") {
		t.Errorf("slow start: %d %s", code, body)
	}
	if !strings.Contains(logged, "/var/lib/safepit/run/sb1/v.sock") {
		t.Errorf("slow start: the log lacks the cause: %s", logged)
	}
	rt.slow = false

	// So does a template this node doesn't have.
	rt.noTmpl = true
	code, body, logged = call("POST", "/internal/v1/sandboxes", `{"id":"sb2","template":"coding-agent"}`)
	if code != http.StatusInternalServerError || !strings.Contains(body, `template \"coding-agent\" is not installed on the node`) || strings.Contains(body, "/var/lib") {
		t.Errorf("no template: %d %s", code, body)
	}
	if !strings.Contains(logged, "/var/lib/safepit/run/sb1/v.sock") {
		t.Errorf("no template: the log lacks the cause: %s", logged)
	}
	rt.noTmpl = false

	// What a client can act on stays in the answer.
	if code, body, _ := call("POST", "/internal/v1/sandboxes", `{"id":"sb1"}`); code != http.StatusInternalServerError || !strings.Contains(body, "sandbox already exists") {
		t.Errorf("same id: %d %s", code, body)
	}
	if code, body, _ := call("POST", "/internal/v1/sandboxes/nope/pause", ""); code != http.StatusNotFound || !strings.Contains(body, "not found") {
		t.Errorf("unknown sandbox: %d %s", code, body)
	}
	if code, body, _ := call("POST", "/internal/v1/sandboxes/sb1/snapshot", `{"new_id":"sb3"}`); code != http.StatusInternalServerError || !strings.Contains(body, "no snapshot store") {
		t.Errorf("snapshot without a store: %d %s", code, body)
	}
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb4"}); err != nil {
		t.Fatal(err)
	}
	if code, body, _ := call("POST", "/internal/v1/sandboxes", `{"id":"sb5"}`); code != http.StatusServiceUnavailable || !strings.Contains(body, "node is full") || !strings.Contains(body, proto.CodeNodeFull) {
		t.Errorf("full node: %d %s", code, body)
	}
}

package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// strictServer has the sandbox sb1 of owner a, on a node that keeps the path
// and the body of what it gets.
func strictServer(t *testing.T) (*testServer, func() []string) {
	s := newTestServer(t, store.NewMemory(), nil)
	var mu sync.Mutex
	var got []string
	s.addNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
		mu.Unlock()
		writeJSON(w, http.StatusOK, proto.NodeSandbox{ID: "sb1", State: proto.StateRunning, Runtime: "local"})
	}))
	s.addSandbox("sb1", "a")
	return s, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := got
		got = nil
		return out
	}
}

func messageOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	d, ok := proto.ParseError(rec.Body.Bytes())
	if !ok {
		t.Fatalf("no error of the API: %d %s", rec.Code, rec.Body)
	}
	return d.Message
}

// A field that is misspelled or of the wrong type is refused with what to send,
// and nothing happens.
func TestMistakesInABodyAreExplained(t *testing.T) {
	s, sent := strictServer(t)
	for _, c := range []struct{ path, body, want string }{
		// The field that made sandboxes that never expire.
		{"POST /v1/sandboxes", `{"timeout":60}`, `unknown field "timeout"; did you mean "timeout_sec"? Valid fields: `},
		{"POST /v1/sandboxes", `{"timeoutSec":60}`, `did you mean "timeout_sec"?`},
		{"POST /v1/sandboxes", `{"timeout_ms":60}`, `did you mean "timeout_sec"?`},
		{"POST /v1/sandboxes", `{"tempalte":"base"}`, `did you mean "template"?`},
		{"POST /v1/sandboxes", `{"cpu":2}`, `did you mean "vcpus"?`},
		{"POST /v1/sandboxes", `{"memory":2048}`, `did you mean "memory_mib"?`},
		{"POST /v1/sandboxes", `{"zzzzzz":1}`, `unknown field "zzzzzz". Valid fields: agent_auth, burst_vcpus, disk_mib, egress, env, idle_pause_sec, memory_mib, metadata, name, placement, preview_auth, queue_sec, run, snapshot, template, timeout_sec, vcpus`},
		{"POST /v1/sandboxes", `{"timeout_sec":"60"}`, `"timeout_sec" must be an integer, not a string`},
		{"POST /v1/sandboxes", `{"timeout_sec":1.5}`, `"timeout_sec" must be an integer`},
		{"POST /v1/sandboxes", `{"timeout_sec":99999999999999999999}`, `"timeout_sec" is too large`},
		{"POST /v1/sandboxes", `{"env":["A=1"]}`, `"env" must be an object with string values, not a list`},
		{"POST /v1/sandboxes", `{"env":{"PORT":3000}}`, `"env.PORT" must be a string, not a number`},
		{"POST /v1/sandboxes", `{"egress":["github.com"]}`, `"egress" must be an object, not a list`},
		{"POST /v1/sandboxes", `{"egress":{"domains":["a.com"]}}`, `unknown field "egress.domains"; did you mean "egress.allow_domains"? Valid fields of "egress": allow_domains, block_private, credentials, intercept_tls, upgrade_https`},
		{"POST /v1/sandboxes", `{"egress":{"allow_domains":"a.com"}}`, `"egress.allow_domains" must be a list of strings, not a string`},
		{"POST /v1/sandboxes", `{"egress":{"credentials":[{"domain":"a.com","header":"X"},{"host":"b.com"}]}}`, `unknown field "egress.credentials[1].host"; did you mean "egress.credentials[1].domain"? Valid fields of "egress.credentials[1]": allow_http, domain, header, secret, value`},
		{"POST /v1/sandboxes", `[]`, `the body must be a JSON object, not a list`},
		{"POST /v1/sandboxes", `"base"`, `the body must be a JSON object, not a string`},
		{"POST /v1/sandboxes", `{"template":"base"`, `bad json: `},
		{"POST /v1/sandboxes", `{"template":"base"} {"timeout_sec":60}`, `bad json: `},

		{"POST /v1/sandboxes/sb1/exec", `{"cmd":"ls -la"}`, `"cmd" must be a list of strings, not a string; to run a command line, send it as "shell"`},
		{"POST /v1/sandboxes/sb1/exec", `{"command":"ls"}`, `unknown field "command"; did you mean "shell"? Valid fields: background, cmd, cwd, env, shell, stdin, timeout_ms, user, wait_ms`},
		{"POST /v1/sandboxes/sb1/exec", `{"command":["ls"]}`, `did you mean "cmd"?`},
		{"POST /v1/sandboxes/sb1/exec", `{"cmd":["ls"],"timeout":60}`, `did you mean "timeout_ms"?`},
		{"POST /v1/sandboxes/sb1/exec", `{"cmd":["sleep",5]}`, `"cmd[1]" must be a string, not a number`},
		{"POST /v1/sandboxes/sb1/exec", `{"cmd":["ls"],"background":"yes"}`, `"background" must be true or false, not a string`},
		{"POST /v1/sandboxes/sb1/desktop/action", `{"action":"click","coordinate":[1,2]}`, `unknown field "coordinate". Valid fields: action, `},
		{"POST /v1/sandboxes/sb1/desktop/action", `{"action":"drag","from":{"x":1,"z":2}}`, `Valid fields of "from": x, y`},

		{"PATCH /v1/sandboxes/sb1", `{"cpus":4}`, `did you mean "vcpus"?`},
		{"POST /v1/sandboxes/sb1/fork", `{"copies":2}`, `did you mean "count"?`},
		{"POST /v1/sandboxes/sb1/rebuild", `{"paths":["/x"]}`, `unknown field "paths"`},
		{"PUT /v1/sandboxes/sb1/leases/me", `{"ttl":60}`, `did you mean "ttl_sec"?`},
		{"PUT /v1/sandboxes/sb1/egress", `{"allow":["a.com"]}`, `did you mean "allow_domains"?`},
		{"PATCH /v1/sandboxes/sb1/egress", `{"allow_domain":["a.com"]}`, `did you mean "allow_domains"?`},
		{"POST /v1/sandboxes/sb1/snapshots", `{"names":"x"}`, `did you mean "name"?`},
		{"POST /v1/sandboxes/sb1/restore", `{"snapshot_id":"x"}`, `did you mean "snapshot"?`},
		{"POST /v1/snapshots/import", `{"image":"a","tag":"b"}`, `unknown field "tag"`},
		{"POST /v1/sandboxes/sb1/desktop/stream", `{"ttl":60}`, `did you mean "ttl_sec"?`},
		{"POST /v1/webhooks", `{"url":"https://example.com","event":"x"}`, `did you mean "events"?`},
		{"PUT /v1/auth-profiles/claude", `{"token":"x"}`, `did you mean "setup_token"?`},
		{"POST /v1/auth-profiles/claude/commit", `{"sandbox":"x"}`, `did you mean "sandbox_id"?`},
	} {
		method, path, _ := strings.Cut(c.path, " ")
		rec := s.call(t.Context(), "a", method, path, c.body)
		if msg := messageOf(t, rec); rec.Code != http.StatusBadRequest || !strings.Contains(msg, c.want) {
			t.Errorf("%s %s\n got %d %s\nwant %s", c.path, c.body, rec.Code, msg, c.want)
		} else if strings.Contains(msg, "proto.") || strings.Contains(msg, "Go ") || strings.Contains(msg, "[]") {
			t.Errorf("%s %s talks of Go: %s", c.path, c.body, msg)
		}
		for _, r := range sent() {
			if !strings.HasPrefix(r, "GET ") {
				t.Errorf("%s %s reached the node: %s", c.path, c.body, r)
			}
		}
	}
	if list, _ := s.cfg.Store.ListSandboxes(t.Context(), "a"); len(list) != 1 {
		t.Errorf("%d sandboxes, want only sb1", len(list))
	}
	if ev, _ := s.cfg.Store.ListUsage(t.Context(), "sb1"); len(ev) != 0 {
		t.Errorf("a refused request counts as usage: %+v", ev)
	}
}

// The error names fields, never what they hold: it may be a secret.
func TestMistakesDoNotEchoValues(t *testing.T) {
	s, _ := strictServer(t)
	for _, body := range []string{
		`{"env":{"KEY":["hunter2"]}}`, `{"egress":{"credentials":["hunter2"]}}`, `{"egress":{"credentials":[{"token":"hunter2"}]}}`,
	} {
		if msg := messageOf(t, s.call(t.Context(), "a", "POST", "/v1/sandboxes", body)); strings.Contains(msg, "hunter2") {
			t.Errorf("%s: %s", body, msg)
		}
	}
	long := messageOf(t, s.call(t.Context(), "a", "POST", "/v1/sandboxes", `{"`+strings.Repeat("x", 1<<16)+`":1}`))
	if len(long) > 1024 {
		t.Errorf("an error of %d bytes", len(long))
	}
}

// What is right goes on as it came, byte for byte, to guests of any age.
func TestAGoodBodyReachesTheGuestAsItCame(t *testing.T) {
	s, sent := strictServer(t)
	for _, body := range []string{
		`{"cmd":["ls"]}`, "{ \"shell\" : \"echo \\u00e9\",\n\t\"env\":{\"A\":\"1\"}, \"timeout_ms\": 1000 }\n",
		`{"cmd":["ls"],"cwd":null,"wait_ms":10,"background":false}`, `{"CMD":["ls"]}`, ``, `null`,
	} {
		if rec := s.call(t.Context(), "a", "POST", "/v1/sandboxes/sb1/exec", body); rec.Code != http.StatusOK {
			t.Errorf("%q: %d %s", body, rec.Code, rec.Body)
		}
		if got := sent(); len(got) != 1 || got[0] != "POST /internal/v1/sandboxes/sb1/guest/v1/exec "+body {
			t.Errorf("%q: the node got %q", body, got)
		}
	}
	const action = `{ "action":"click", "x":1,"y":2 }`
	s.want(http.StatusOK, "a", "POST", "/v1/sandboxes/sb1/desktop/action", action)
	if got := sent(); len(got) != 1 || !strings.HasSuffix(got[0], "/guest/v1/desktop/action "+action) {
		t.Errorf("the node got %q", got)
	}
	big := `{"cmd":["cat"],"stdin":"` + strings.Repeat("x", 1<<20) + `"}`
	if msg := messageOf(t, s.call(t.Context(), "a", "POST", "/v1/sandboxes/sb1/exec", big)); msg != "request body is over the 1 MiB limit" {
		t.Errorf("a body over the limit: %s", msg)
	}
	if got := sent(); len(got) != 0 {
		t.Errorf("a body over the limit reached the node (%d requests)", len(got))
	}
}

// An unknown sandbox is told before a mistake in the body, as before.
func TestAnExecInNoSandboxIs404(t *testing.T) {
	s, _ := strictServer(t)
	s.want(http.StatusNotFound, "a", "POST", "/v1/sandboxes/none/exec", `{"command":"ls"}`)
	s.want(http.StatusNotFound, "b", "POST", "/v1/sandboxes/sb1/exec", `{"command":"ls"}`)
}

// A refused request leaves its Idempotency-Key free for the corrected one.
func TestIdempotencyKeyAfterAMistake(t *testing.T) {
	s, _ := policyServer(t, store.NewMemory(), nil)
	key := map[string]string{proto.HeaderIdempotencyKey: "k1"}
	if rec := s.callWith("a", "POST", "/v1/sandboxes", `{"timeout":60}`, key); rec.Code != http.StatusBadRequest {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	first := s.callWith("a", "POST", "/v1/sandboxes", `{"timeout_sec":60}`, key)
	again := s.callWith("a", "POST", "/v1/sandboxes", `{"timeout_sec":60}`, key)
	if first.Code != http.StatusCreated || again.Code != http.StatusCreated || first.Body.String() != again.Body.String() ||
		again.Header().Get(proto.HeaderReplayed) != "true" {
		t.Errorf("%d %s\n%d %s", first.Code, first.Body, again.Code, again.Body)
	}
}

// Nodes of another version may send fields that this gateway doesn't know.
func TestTheNodeContractStaysLenient(t *testing.T) {
	s, _ := strictServer(t)
	req := httptest.NewRequest("POST", "http://api.test.local/internal/v1/nodes/n1/events", strings.NewReader(`{"events":[],"from_the_future":1}`))
	req.Header.Set("Authorization", "Bearer node-token-1")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

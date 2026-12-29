package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// events are the data lines of a stream; named: every one has its type before.
func events(t *testing.T, body string, named bool) []string {
	t.Helper()
	var out []string
	for _, e := range strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n") {
		name, data, ok := "", e, true
		if named {
			name, data, ok = strings.Cut(e, "\n")
		}
		data, isData := strings.CutPrefix(data, "data: ")
		if !ok || !isData {
			t.Fatalf("event %q", e)
		}
		if named {
			var typed struct{ Type string }
			if err := json.Unmarshal([]byte(data), &typed); err != nil || typed.Type == "" || name != "event: "+typed.Type {
				t.Errorf("event %q of type %q, %v", name, typed.Type, err)
			}
		} else if data != "[DONE]" && !json.Valid([]byte(data)) {
			t.Errorf("not JSON: %s", data)
		}
		out = append(out, data)
	}
	return out
}

func TestServeStreams(t *testing.T) {
	for path, tc := range map[string]struct {
		named bool
		last  string // what the last event says
	}{
		"/v1/messages":                 {true, "message_stop"},
		"/backend-api/codex/responses": {true, "response.completed"},
		"/v1/chat/completions":         {false, "[DONE]"},
		"/v1beta/models/gemini-probe:streamGenerateContent?alt=sse": {false, `"finishReason":"STOP"`},
	} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			serve(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}")))
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" || !w.Flushed {
				t.Fatalf("answer %d %v", w.Code, w.Header())
			}
			l := events(t, w.Body.String(), tc.named)
			if !strings.Contains(l[len(l)-1], tc.last) {
				t.Errorf("last event %s", l[len(l)-1])
			}
			if !strings.Contains(w.Body.String(), "PROBE-OK") {
				t.Error("no answer in it")
			}
		})
	}
}

func TestServeOther(t *testing.T) {
	for path, want := range map[string]struct {
		code int
		says string
	}{
		"/api/hello": {http.StatusOK, "hello"},
		"/v1/models": {http.StatusNotFound, "no such path"},
	} {
		w := httptest.NewRecorder()
		serve(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want.code || !json.Valid(w.Body.Bytes()) || !strings.Contains(w.Body.String(), want.says) {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

// probe.sh reads these lines: they say whose key came, not the key.
func TestServeLogsWhoseKey(t *testing.T) {
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = old })
	req := httptest.NewRequest(http.MethodPost, "https://api.example/v1/messages?beta=true", strings.NewReader("12345"))
	req.Header.Set("Authorization", "Bearer REAL-one")
	req.Header.Set("X-Api-Key", "sp-proxy-managed")
	req.Header.Set("Accept-Encoding", "gzip")
	serve(httptest.NewRecorder(), req)
	os.Stdout = old
	w.Close()
	line, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Host, Method, Path string
		Bytes              int
		Headers            map[string]string
	}
	if err := json.Unmarshal(line, &got); err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	if got.Host != "api.example" || got.Method != "POST" || got.Path != "/v1/messages?beta=true" || got.Bytes != 5 {
		t.Errorf("logged %+v", got)
	}
	h := got.Headers
	if len(h) != 3 || h["Authorization"] != "from-host" || h["X-Api-Key"] != "placeholder" || h["Accept-Encoding"] != "gzip" {
		t.Errorf("headers %v", h)
	}
	if strings.Contains(string(line), "REAL-one") {
		t.Errorf("the key is in the log: %s", line)
	}
}

// The CA that is written out is what makes the certificate good, for the hosts
// it was asked for and no others.
func TestIssue(t *testing.T) {
	cert, ca := issue([]string{"api.example", "auth.example"})
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatalf("no CA in %s", ca)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(serve))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()
	for host, good := range map[string]bool{"api.example": true, "auth.example": true, "other.example": false} {
		c, err := tls.Dial("tcp", srv.Listener.Addr().String(), &tls.Config{RootCAs: roots, ServerName: host})
		if (err == nil) != good {
			t.Errorf("%s: %v", host, err)
		}
		if err == nil {
			c.Close()
		}
	}
	if _, err := tls.Dial("tcp", srv.Listener.Addr().String(), &tls.Config{RootCAs: x509.NewCertPool(), ServerName: "api.example"}); err == nil {
		t.Error("good without its CA")
	}
}

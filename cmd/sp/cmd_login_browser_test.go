package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/proto"
)

// fakeService is what a service has to have for `sp login`.
type fakeService struct {
	*httptest.Server
	mu     sync.Mutex
	issuer string
	meta   func(m map[string]any)
	code   func(m map[string]any)
	// answers are those of the token endpoint, one after the other; the last
	// one stays.
	answers []answer
	forms   []url.Values
	auth    []string // Authorization headers
}

type answer struct {
	status int
	body   map[string]any
}

func refusal(code string) answer { return answer{400, map[string]any{"error": code}} }

// agreed is an answer with the key and what more says.
func agreed(key string, more ...any) answer {
	m := map[string]any{"access_token": key, "token_type": "Bearer"}
	for i := 0; i < len(more); i += 2 {
		m[more[i].(string)] = more[i+1]
	}
	return answer{200, m}
}

func newService(t *testing.T, path string, answers ...answer) *fakeService {
	t.Helper()
	old := loginSecond
	loginSecond = time.Millisecond
	t.Cleanup(func() { loginSecond = old })
	s := &fakeService{answers: answers}
	write := func(w http.ResponseWriter, m map[string]any, change func(map[string]any)) {
		if change != nil {
			change(m)
		}
		_ = json.NewEncoder(w).Encode(m)
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /.well-known/oauth-authorization-server" + path:
			write(w, map[string]any{"issuer": s.issuer, "device_authorization_endpoint": s.URL + "/d", "token_endpoint": s.URL + "/t"}, s.meta)
		case "POST /d":
			s.forms = append(s.forms, r.PostForm)
			write(w, map[string]any{"device_code": "dev-1", "user_code": "WDJB-MJHT", "verification_uri": s.URL + "/device",
				"verification_uri_complete": s.URL + "/device?code=WDJB-MJHT", "expires_in": 5000, "interval": 1}, s.code)
		case "POST /t":
			s.forms = append(s.forms, r.PostForm)
			a := s.answers[0]
			if len(s.answers) > 1 {
				s.answers = s.answers[1:]
			}
			w.WriteHeader(a.status)
			write(w, a.body, nil)
		default:
			t.Errorf("sp asked for %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(s.Close)
	s.issuer = s.URL + path
	return s
}

func TestLoginWithABrowser(t *testing.T) {
	t.Setenv("SAFEPIT_URL", "")
	t.Setenv("SAFEPIT_API_KEY", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	pending := refusal("authorization_pending")
	s := newService(t, "/acme", pending, answer{status: 503}, refusal("slow_down"), pending)
	a, err := app.Start(context.Background(), app.Config{Role: "all", Runtime: "local", Domain: "safepit-cli.test", DataDir: t.TempDir(), Store: "memory",
		LoginURL: s.issuer, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	s.answers = append(s.answers, agreed(a.APIKey))

	out, said, err := runCLI(t, "", func() error { return cmdLogin([]string{"--url", a.URL, "--no-browser"}) })
	if err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if !strings.Contains(said, "WDJB-MJHT") || !strings.Contains(said, s.URL+"/device?code=") || strings.Contains(out+said, a.APIKey) || !strings.HasPrefix(out, "logged in to "+a.URL+" as ") {
		t.Errorf("out %q, said %q", out, said)
	}
	saved := func() bool {
		cfg, _, err := cliLoadConfig()
		return err == nil && cfg.APIKey == a.APIKey && cfg.URL == a.URL
	}
	if !saved() {
		t.Error("the key is not saved")
	}
	host, _ := os.Hostname()
	if f := s.forms[0]; f.Get("client_id") != "sp" || f.Get("device_name") != host {
		t.Errorf("asked for a code with %v", f)
	}
	if f := s.forms[1]; len(s.forms) != 6 || f.Get("grant_type") != deviceGrant || f.Get("device_code") != "dev-1" || f.Get("client_id") != "sp" {
		t.Errorf("asked %d times, with %v", len(s.forms), f)
	}
	for _, h := range s.auth {
		if h != "" {
			t.Error("the service got an Authorization header")
		}
	}

	// A key from stdin doesn't need the service.
	if _, said, err := runCLI(t, a.APIKey+"\n", func() error { return cmdLogin([]string{"--url", a.URL}) }); err != nil || len(s.forms) != 6 {
		t.Errorf("%v %q", err, said)
	}
	if _, _, err := runCLI(t, "", func() error { return cmdLogin([]string{"--paste", "--no-browser"}) }); err == nil {
		t.Error("--paste with --no-browser is taken")
	}
	// A key that the server doesn't know is not saved.
	s.answers = []answer{agreed("not-a-key-of-it")}
	if _, _, err := runCLI(t, "", func() error { return cmdLogin([]string{"--url", a.URL, "--no-browser"}) }); err == nil || !saved() {
		t.Errorf("a wrong key: %v", err)
	}
}

// Servers without a page to log in at, older ones among them, take a key.
func TestLoginWithoutAPage(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"old":   http.NotFound,
		"none":  func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"version":"1"}`) },
		"other": func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `<html>`) },
	} {
		srv := httptest.NewServer(h)
		if issuer, err := findLogin(srv.URL, ""); issuer != "" || err != nil {
			t.Errorf("%s: %q %v", name, issuer, err)
		}
		if _, _, err := runCLI(t, "", func() error { return cmdLogin([]string{"--url", srv.URL, "--no-browser"}) }); err == nil || !strings.Contains(err.Error(), "no page to log in at") {
			t.Errorf("%s: %v", name, err)
		}
		srv.Close()
		if _, err := findLogin(srv.URL, ""); err == nil {
			t.Errorf("%s: a server that is not there has no page", name)
		}
	}
}

func TestLoginRefused(t *testing.T) {
	set := func(k string, v any) func(map[string]any) { return func(m map[string]any) { m[k] = v } }
	key := agreed("k")
	for name, tc := range map[string]struct {
		answer     answer
		meta, code func(map[string]any)
		want       string
	}{
		"denied":           {answer: refusal("access_denied"), want: "refused in the browser"},
		"expired":          {answer: refusal("expired_token"), want: "in time"},
		"never agreed":     {answer: refusal("authorization_pending"), code: set("expires_in", 30), want: "in time"},
		"never answers":    {answer: answer{status: 500}, code: set("expires_in", 30), want: "in time"},
		"other error":      {answer: answer{400, map[string]any{"error": "invalid_client", "error_description": "no such client"}}, want: "no such client"},
		"to be renewed":    {answer: agreed("k", "refresh_token", "r"), want: "expires"},
		"ends":             {answer: agreed("k", "expires_in", 3600), want: "expires"},
		"nothing":          {answer: answer{status: 200}, want: "no API key"},
		"key with a break": {answer: agreed("k\nX: y"), want: "no API key"},
		"another issuer":   {answer: key, meta: set("issuer", "https://evil.example.com"), want: "evil.example.com"},
		"token over http":  {answer: key, meta: set("token_endpoint", "http://example.com/t"), want: "https"},
		"code over http":   {answer: key, meta: set("device_authorization_endpoint", "http://example.com/d"), want: "https"},
		"page is a file":   {answer: key, code: set("verification_uri_complete", "file:///etc/passwd"), want: "whole URL"},
		"page is a script": {answer: key, code: set("verification_uri", "javascript:alert(1)"), want: "whole URL"},
		"no page":          {answer: key, code: set("verification_uri", ""), want: "whole URL"},
		"no code":          {answer: key, code: set("user_code", ""), want: "no code"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(t, "", tc.answer)
			s.meta, s.code = tc.meta, tc.code
			opened, got := "", ""
			_, said, err := runCLI(t, "", func() (err error) {
				got, err = newDeviceLogin(s.issuer, func(u string) error { opened = u; return nil }).run(t.Context())
				return err
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) || got != "" {
				t.Errorf("%q %v (%q)", got, err, said)
			}
			if opened != "" && opened != s.URL+"/device?code=WDJB-MJHT" {
				t.Errorf("opened %q", opened)
			}
		})
	}
}

// What the service says can't write on the terminal, and a redirect can't take
// the device code elsewhere.
func TestLoginDoesNotTrustTheService(t *testing.T) {
	s := newService(t, "", agreed("k"))
	s.code = func(m map[string]any) { m["user_code"] = "A\x1b[2J" }
	login := func() (string, error) {
		_, said, err := runCLI(t, "", func() error {
			_, err := newDeviceLogin(s.issuer, nil).run(t.Context())
			return err
		})
		return said, err
	}
	if said, err := login(); err != nil || strings.Contains(said, "\x1b") {
		t.Errorf("%v %q", err, said)
	}

	away := make(chan struct{}, 100)
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { away <- struct{}{} }))
	defer other.Close()
	moved := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer moved.Close()
	s.meta = func(m map[string]any) { m["token_endpoint"] = moved.URL }
	s.code = func(m map[string]any) { m["expires_in"] = 200 }
	if _, err := login(); err == nil || len(away) != 0 {
		t.Errorf("%v, %d requests went elsewhere", err, len(away))
	}
}

func TestMetadataURL(t *testing.T) {
	for issuer, want := range map[string]string{
		"https://a.example":       "https://a.example/.well-known/oauth-authorization-server",
		"https://a.example/":      "https://a.example/.well-known/oauth-authorization-server",
		"https://a.example:8/x/y": "https://a.example:8/.well-known/oauth-authorization-server/x/y",
	} {
		if got, err := metadataURL(issuer); err != nil || got != want {
			t.Errorf("%s: %q %v", issuer, got, err)
		}
	}
}

// The server tells a login from other uses of a key by the name that sp has then.
func TestLoginSaysThatItIsOne(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var names []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		names = append(names, r.UserAgent())
		io.WriteString(w, "[]")
	}))
	defer srv.Close()
	home := t.TempDir()
	c := exec.Command(os.Args[0], "-test.run=^TestUsageHelper$")
	c.Env = append(os.Environ(), `SAFEPIT_TEST_USAGE_ARGS=["login","--url","`+srv.URL+`"]`, "HOME="+home, "XDG_CONFIG_HOME="+home, "SAFEPIT_URL=", "SAFEPIT_API_KEY=")
	c.Stdin = strings.NewReader("a key\n")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if code, _, errOut := spProcess(t, []string{"SAFEPIT_URL=" + srv.URL, "SAFEPIT_API_KEY=k"}, "ls"); code != 0 {
		t.Fatalf("exit %d, %s", code, errOut)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"sp/" + version + proto.LoginMark, "sp/" + version}; !slices.Equal(names, want) {
		t.Errorf("%q, want %q", names, want)
	}
}

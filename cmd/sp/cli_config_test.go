package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("SAFEPIT_URL", "")
	t.Setenv("SAFEPIT_API_KEY", "")
	return home
}

func captureCLI(t *testing.T, stdin io.Reader) (out, errBuf *bytes.Buffer) {
	t.Helper()
	oldIn, oldOut, oldErr := cliIn, cliOut, cliErr
	var ob, eb bytes.Buffer
	if stdin != nil {
		cliIn = stdin
	} else {
		cliIn = strings.NewReader("")
	}
	cliOut, cliErr = &ob, &eb
	t.Cleanup(func() {
		cliIn, cliOut, cliErr = oldIn, oldOut, oldErr
	})
	return &ob, &eb
}

func TestConfigFileModeAndContent(t *testing.T) {
	home := setupTestHome(t)
	path, err := cliConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(path, home) {
		t.Fatalf("config path %s not under temp home %s", path, home)
	}
	saved, err := cliSaveConfig(cliConfig{URL: "http://example.com:8080", APIKey: "sp_first"})
	if err != nil {
		t.Fatal(err)
	}
	if saved != path {
		t.Fatalf("saved %s, want %s", saved, path)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("config mode %o, want 600", st.Mode().Perm())
	}
	b, _ := os.ReadFile(path)
	var cfg cliConfig
	if err := json.Unmarshal(b, &cfg); err != nil || cfg.URL != "http://example.com:8080" || cfg.APIKey != "sp_first" {
		t.Fatalf("config content %q err=%v", b, err)
	}
	// A pre-existing looser file is replaced with 0600.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cliSaveConfig(cliConfig{URL: "http://other.example", APIKey: "sp_second"}); err != nil {
		t.Fatal(err)
	}
	st, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("overwritten config mode %o, want 600", st.Mode().Perm())
	}
	matches, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".config-*"))
	if len(matches) != 0 {
		t.Fatalf("leftover temp files: %v", matches)
	}
}

func TestResolvePrecedenceAndKeyScope(t *testing.T) {
	setupTestHome(t)

	// Defaults with no config and no env.
	base, cfg, _, err := cliResolveURL("")
	if err != nil || base != "http://localhost:8080" || cfg.URL != "" {
		t.Fatalf("default URL: %q %+v %v", base, cfg, err)
	}
	if _, _, err := cliResolveConn(""); err == nil || !strings.Contains(err.Error(), "no API key set") {
		t.Fatalf("want no API key error, got %v", err)
	}

	// Saved config.
	if _, err := cliSaveConfig(cliConfig{URL: "http://file.example:8080", APIKey: "sp_file_key"}); err != nil {
		t.Fatal(err)
	}
	base, key, err := cliResolveConn("")
	if err != nil || base != "http://file.example:8080" || key != "sp_file_key" {
		t.Fatalf("file config: %q %q %v", base, key, err)
	}

	// --url wins over env and file.
	t.Setenv("SAFEPIT_URL", "http://env.example:8080")
	base, _, _, err = cliResolveURL("http://flag.example:8080")
	if err != nil || base != "http://flag.example:8080" {
		t.Fatalf("flag precedence: %q %v", base, err)
	}
	base, _, _, err = cliResolveURL("")
	if err != nil || base != "http://env.example:8080" {
		t.Fatalf("env precedence: %q %v", base, err)
	}

	// The file key is not sent to a different URL.
	_, _, err = cliResolveConn("http://flag.example:8080")
	if err == nil {
		t.Fatal("file key used for a different URL")
	}
	if !strings.Contains(err.Error(), "http://file.example:8080") || !strings.Contains(err.Error(), "http://flag.example:8080") {
		t.Fatalf("unhelpful key scope error: %v", err)
	}
	if strings.Contains(err.Error(), "sp_file_key") {
		t.Fatalf("key leaked in error: %v", err)
	}
	_, _, err = cliResolveConn("")
	if err == nil || strings.Contains(err.Error(), "sp_file_key") {
		t.Fatalf("env URL with file key: %v", err)
	}

	// The same URL (ignoring a trailing slash) may use the file key.
	t.Setenv("SAFEPIT_URL", "http://file.example:8080/")
	base, key, err = cliResolveConn("")
	if err != nil || key != "sp_file_key" || base != "http://file.example:8080" {
		t.Fatalf("same URL: %q %q %v", base, key, err)
	}

	// Environment key wins for any URL.
	t.Setenv("SAFEPIT_API_KEY", "sp_env_key")
	base, key, err = cliResolveConn("http://flag.example:8080")
	if err != nil || base != "http://flag.example:8080" || key != "sp_env_key" {
		t.Fatalf("env key: %q %q %v", base, key, err)
	}

	// Config with key but no URL is rejected.
	if _, err := cliSaveConfig(cliConfig{URL: "", APIKey: "sp_orphan"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SAFEPIT_API_KEY", "")
	_, _, err = cliResolveConn("")
	if err == nil || !strings.Contains(err.Error(), "no URL") {
		t.Fatalf("orphan key: %v", err)
	}
}

func TestConfigMalformed(t *testing.T) {
	setupTestHome(t)
	path, err := cliConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = cliResolveConn("")
	if err == nil || !strings.Contains(err.Error(), "config") {
		t.Fatalf("want config parse error, got %v", err)
	}
}

func TestLoginPiped(t *testing.T) {
	setupTestHome(t)
	const key = "sp_piped_login_key"
	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/sandboxes" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(401)
			fmt := `{"error":"invalid API key"}`
			w.Write([]byte(fmt))
			return
		}
		w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	out, errBuf := captureCLI(t, strings.NewReader(key+"\n"))
	if err := cmdLogin([]string{"--url", srv.URL}); err != nil {
		t.Fatalf("login: %v (stderr %q)", err, errBuf.String())
	}
	if seenAuth != "Bearer "+key {
		t.Fatalf("auth header: %q", seenAuth)
	}
	if !strings.Contains(out.String(), "logged in to "+srv.URL) {
		t.Fatalf("login output: %q", out.String())
	}
	cfg, path, err := cliLoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.URL != srv.URL || cfg.APIKey != key {
		t.Fatalf("saved config: %+v", cfg)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("config mode: %v %v", st, err)
	}
}

// An installer logs in with --keep: a login to another server isn't its to replace.
func TestLoginKeepsAnotherServer(t *testing.T) {
	setupTestHome(t)
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	login := func(key string) string {
		t.Helper()
		_, errBuf := captureCLI(t, strings.NewReader(key+"\n"))
		if err := cmdLogin([]string{"--keep", "--url", srv.URL}); err != nil {
			t.Fatal(err)
		}
		return errBuf.String()
	}
	saved := func() cliConfig {
		t.Helper()
		cfg, _, err := cliLoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	login("first")
	login("second") // the same server: a new key replaces the old one
	if got := saved(); got.URL != srv.URL || got.APIKey != "second" {
		t.Errorf("saved %+v", got)
	}

	asked = 0
	for _, other := range []cliConfig{{URL: "https://other.example", APIKey: "theirs"}, {URL: srv.URL, APIKey: "theirs", SSH: "me@host"}} {
		if _, err := cliSaveConfig(other); err != nil {
			t.Fatal(err)
		}
		said := login("third")
		if got := saved(); got != other || asked != 0 || !strings.Contains(said, "kept the login to "+other.URL) {
			t.Errorf("saved %+v, %d requests, said %q", got, asked, said)
		}
	}
}

func TestLoginFailures(t *testing.T) {
	setupTestHome(t)
	const key = "sp_secret_login_key"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"error":"invalid API key"}`))
	}))
	defer srv.Close()
	_, _ = captureCLI(t, strings.NewReader(key+"\n"))
	err := cmdLogin([]string{"--url", srv.URL})
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("want 401 error, got %v", err)
	}
	path, _ := cliConfigPath()
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("config must not be saved on 401: %v", statErr)
	}

	// Server echoing the key must not leak it into the error.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"bad key ` + key + `"}`))
	}))
	defer srv2.Close()
	_, _ = captureCLI(t, strings.NewReader(key+"\n"))
	err = cmdLogin([]string{"--url", srv2.URL})
	if err == nil || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("key leaked or missing redaction: %v", err)
	}

	// Empty input.
	_, _ = captureCLI(t, strings.NewReader("\n"))
	if err := cmdLogin([]string{"--url", srv.URL}); err == nil || !strings.Contains(err.Error(), "no API key") {
		t.Fatalf("empty key: %v", err)
	}
}

func TestLoginUsesEnvURL(t *testing.T) {
	setupTestHome(t)
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL+"/")
	_, _ = captureCLI(t, strings.NewReader("sp_k\n"))
	if err := cmdLogin(nil); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/sandboxes" {
		t.Fatalf("request path: %q", gotPath)
	}
	cfg, _, _ := cliLoadConfig()
	if cfg.URL != srv.URL || cfg.APIKey != "sp_k" {
		t.Fatalf("saved %+v", cfg)
	}
}

func TestLsTableEscapesControlCharacters(t *testing.T) {
	setupTestHome(t)
	t.Setenv("SAFEPIT_URL", "http://unused")
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	now := time.Now().UTC()
	list := []map[string]any{
		{
			"id":         "sb\x1b[31mred",
			"state":      "run\ning",
			"template":   "ba\tse",
			"node_id":    "node\x07x",
			"created_at": now.Add(-90 * time.Second),
			"expires_at": now.Add(2 * time.Hour),
		},
		{
			"id":         "sbplain",
			"state":      "running",
			"template":   "base",
			"node_id":    "n1",
			"created_at": now.Add(-30 * time.Second),
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sp_k" {
			w.WriteHeader(401)
			w.Write([]byte(`{"error":"invalid API key"}`))
			return
		}
		json.NewEncoder(w).Encode(list)
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)

	out, errBuf := captureCLI(t, nil)
	if err := cmdLs(nil); err != nil {
		t.Fatalf("ls: %v %q", err, errBuf.String())
	}
	text := out.String()
	if strings.ContainsAny(text, "\x1b\x07\t") {
		t.Fatalf("control characters reached the table: %q", text)
	}
	for _, want := range []string{"ID", "STATE", "TEMPLATE", "NODE", "AGE", "EXPIRES", `sb\x1b[31mred`, `run\x0aing`, `ba\x09se`, `node\x07x`, "in 2h", "1m"} {
		if !strings.Contains(text, want) {
			t.Errorf("table missing %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "\n") != 3 {
		t.Fatalf("expected header + 2 rows, got:\n%s", text)
	}

	out, errBuf = captureCLI(t, nil)
	if err := cmdLs([]string{"--json"}); err != nil {
		t.Fatalf("json: %v %q", err, errBuf.String())
	}
	var parsed []map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil || len(parsed) != 2 {
		t.Fatalf("json output: %q %v", out.String(), err)
	}
	_, _ = captureCLI(t, nil)
	if err := cmdLs([]string{"--json", "-q"}); err == nil {
		t.Fatal("--json with -q must fail")
	}
}

func TestLsQuiet(t *testing.T) {
	setupTestHome(t)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"id":"sbone","state":"running","template":"base","node_id":"n1","created_at":"2026-12-21T10:00:00Z"},{"id":"sbtwo","state":"running","template":"base","node_id":"n1","created_at":"2026-12-21T10:00:00Z"}]`))
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	out, _ := captureCLI(t, nil)
	if err := cmdLs([]string{"-q"}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "sbone\nsbtwo\n" {
		t.Fatalf("-q output: %q", out.String())
	}
}

func TestActionableErrors(t *testing.T) {
	setupTestHome(t)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	// 401
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"error":"invalid API key"}`))
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	_, _ = captureCLI(t, nil)
	if err := cmdLs(nil); err == nil || !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("401 message: %v", err)
	}
	// 404
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		w.Write([]byte(`{"error":"sandbox not found"}`))
	}))
	defer srv2.Close()
	t.Setenv("SAFEPIT_URL", srv2.URL)
	_, errBuf := captureCLI(t, nil)
	if err := cmdRm([]string{"sbmissing"}); err == nil || !strings.Contains(err.Error(), "could not be removed") {
		t.Fatalf("rm error: %v", err)
	}
	if !strings.Contains(errBuf.String(), "not found (HTTP 404)") {
		t.Fatalf("rm stderr: %q", errBuf.String())
	}
	// Unreachable server.
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url3 := srv3.URL
	srv3.Close()
	t.Setenv("SAFEPIT_URL", url3)
	_, _ = captureCLI(t, nil)
	if err := cmdLs(nil); err == nil || !strings.Contains(err.Error(), "cannot reach server at "+url3) {
		t.Fatalf("unreachable message: %v", err)
	}
}

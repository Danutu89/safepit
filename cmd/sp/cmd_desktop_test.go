package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestDesktop(t *testing.T) {
	const link = "http://6080-sb1.example.test/?safepit_token=k.sig"
	for _, tc := range []struct {
		name, args string
		status     int
		answer     string
		wantCmd    string
		wantOut    string
		wantErr    string
	}{
		{"start", "sb1", 200, `{"exit_code":0}`, "desktop start", link + "\n", ""},
		{"stop", "--stop sb1", 200, `{"exit_code":0}`, "desktop stop", "", ""},
		{"no user", "sb1", 400, `{"error":"there is no user \"dev\" in the sandbox"}`, "desktop start", "", "has no desktop"},
		{"no command", "sb1", 200, `{"exit_code":-1,"error":"exec: \"desktop\": executable file not found in $PATH"}`, "desktop start", "", "has no desktop"},
		{"failed", "sb1", 200, `{"exit_code":1,"stderr":"desktop: page_up: not ready\n"}`, "desktop start", "", "exit code 1: desktop: page_up: not ready"},
		{"timeout", "sb1", 200, `{"exit_code":-1,"timed_out":true,"error":"timed out"}`, "desktop start", "", "no answer after 60 s"},
		{"no sandbox", "sb1", 404, `{"error":"sandbox not found"}`, "desktop start", "", "not found"},
		{"no id", "", 0, "", "", "", "usage"},
		{"two ids", "sb1 sb2", 0, "", "", "", "usage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupTestHome(t)
			var ran string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /v1/sandboxes/sb1/exec":
					var req proto.ExecRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					ran = strings.Join(req.Cmd, " ")
					if req.User != "dev" || req.TimeoutMs <= 0 {
						t.Errorf("exec as %q with timeout %d", req.User, req.TimeoutMs)
					}
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.answer)
				case "GET /v1/sandboxes/sb1/preview/6080":
					json.NewEncoder(w).Encode(map[string]string{"url": link})
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()
			t.Setenv("SAFEPIT_API_KEY", "sp_test_key")
			args := append([]string{"--url", srv.URL}, strings.Fields(tc.args)...)
			out, _, err := runCLI(t, "", func() error { return cmdDesktop(args) })
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("error %v, want %q", err, tc.wantErr)
			}
			if out != tc.wantOut || ran != tc.wantCmd {
				t.Errorf("printed %q after %q, want %q after %q", out, ran, tc.wantOut, tc.wantCmd)
			}
		})
	}
}

func TestDesktopStream(t *testing.T) {
	const link = "http://6080-sb1.example.test/.safepit/stream/only-this-desktop/"
	for _, tc := range []struct {
		name, args string
		want       string // the calls, in order
		wantOut    string
		wantErr    string
	}{
		{"to watch", "--stream sb1", `exec desktop start; POST {"view_only":true,"ttl_sec":3600}`, link + "\n", ""},
		{"to watch, said", "--stream --view-only --ttl 1m sb1", `exec desktop start; POST {"view_only":true,"ttl_sec":60}`, link + "\n", ""},
		{"to control", "--stream --view-only=false --ttl 24h sb1", `exec desktop start; POST {"view_only":false,"ttl_sec":86400}`, link + "\n", ""},
		{"revoke", "--revoke sb1", "DELETE ", "", ""},
		// It must not print the link that controls the desktop instead.
		{"view-only alone", "--view-only sb1", "", "", "made with --stream"},
		{"ttl alone", "--ttl 5m sb1", "", "", "made with --stream"},
		{"ttl of a revoke", "--revoke --ttl 5m sb1", "", "", "made with --stream"},
		{"too short", "--stream --ttl 59s sb1", "", "", "from 1m to 24h"},
		{"too long", "--stream --ttl 24h1s sb1", "", "", "from 1m to 24h"},
		{"stream and stop", "--stream --stop sb1", "", "", "use one of"},
		{"stream and revoke", "--stream --revoke sb1", "", "", "use one of"},
		{"stop and revoke", "--stop --revoke sb1", "", "", "use one of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupTestHome(t)
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				switch r.URL.Path {
				case "/v1/sandboxes/sb1/exec":
					var req proto.ExecRequest
					json.Unmarshal(b, &req)
					calls = append(calls, "exec "+strings.Join(req.Cmd, " "))
					io.WriteString(w, `{"exit_code":0}`)
				case "/v1/sandboxes/sb1/desktop/stream":
					calls = append(calls, r.Method+" "+string(b))
					if r.Method == "DELETE" {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					w.WriteHeader(http.StatusCreated)
					json.NewEncoder(w).Encode(proto.DesktopStream{URL: link})
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()
			t.Setenv("SAFEPIT_API_KEY", "sp_test_key")
			args := append([]string{"--url", srv.URL}, strings.Fields(tc.args)...)
			out, _, err := runCLI(t, "", func() error { return cmdDesktop(args) })
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("error %v, want %q", err, tc.wantErr)
			}
			if got := strings.Join(calls, "; "); out != tc.wantOut || got != tc.want {
				t.Errorf("printed %q after %q, want %q after %q", out, got, tc.wantOut, tc.want)
			}
		})
	}
}

func TestDesktopScreenshot(t *testing.T) {
	setupTestHome(t)
	const image = "\x89PNG\r\n\x1a\n\x00\xff"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/sandboxes/sb1/desktop/screenshot":
			io.WriteString(w, image)
		case "GET /v1/sandboxes/sb2/desktop/screenshot":
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"the desktop is not running"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_API_KEY", "sp_test_key")
	t.Setenv("SAFEPIT_URL", srv.URL)
	run := func(args ...string) (string, error) {
		t.Helper()
		out, _, err := runCLI(t, "", func() error { return cmdDesktop(append([]string{"screenshot"}, args...)) })
		return out, err
	}

	if out, err := run("sb1"); err != nil || out != image {
		t.Errorf("printed %q, %v", out, err)
	}
	file := filepath.Join(t.TempDir(), "screen.png")
	if out, err := run("sb1", "-o", file); err != nil || out != "" {
		t.Errorf("with a file, printed %q, %v", out, err)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != image {
		t.Errorf("wrote %q, %v", b, err)
	}
	missing := filepath.Join(t.TempDir(), "none.png")
	if _, err := run("-o", missing, "sb2"); err == nil || !strings.Contains(err.Error(), "the desktop is not running") {
		t.Errorf("error %v", err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("a file without an image: %v", err)
	}
	for _, args := range [][]string{{}, {"sb1", "sb2"}} {
		if _, err := run(args...); err == nil {
			t.Errorf("%q: no error", args)
		}
	}
}

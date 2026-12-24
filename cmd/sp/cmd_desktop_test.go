package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

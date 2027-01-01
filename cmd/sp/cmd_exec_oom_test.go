package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The exit code alone (137, also when the guest has none) says nothing about
// memory.
func TestExecSaysOutOfMemory(t *testing.T) {
	for exit, wantCode := range map[string]int{`{"type":"exit","exit_code":-1,"oom_killed":true}`: 137, `{"type":"exit","exit_code":137,"oom_killed":true,"oom_kills":1}`: 137, `{"type":"exit","exit_code":2,"oom_kills":1}`: 2} {
		setupTestHome(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: exit\ndata: "+exit+"\n\n")
		}))
		t.Setenv("SAFEPIT_API_KEY", "sp_test_key")
		code := -2
		_, errOut, err := runCLI(t, "", func() (err error) {
			code, err = cmdExec([]string{"--url", srv.URL, "sb1", "--", "build"})
			return err
		})
		srv.Close()
		if err != nil || code != wantCode || !strings.Contains(errOut, "ran out of memory") || strings.Contains(errOut, "failed to start") {
			t.Errorf("%s: exit code %d, %v, %q", exit, code, err, errOut)
		}
	}
}

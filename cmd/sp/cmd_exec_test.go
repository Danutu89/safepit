package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

// Output that could not be written is a failure, even if the command was fine.
func TestLostOutputIsAnError(t *testing.T) {
	setupTestHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			fmt.Fprint(w, "data: {\"type\":\"stdout\",\"data\":\"hi\"}\n\n")
			w.(http.Flusher).Flush()
			// The command goes on until the client gives up on it.
			<-r.Context().Done()
		case r.Method == http.MethodPost:
			fmt.Fprint(w, `{"id":"abc"}`)
		default:
			fmt.Fprint(w, `[{"id":"abc"}]`)
		}
	}))
	defer srv.Close()
	t.Setenv("SAFEPIT_URL", srv.URL)
	t.Setenv("SAFEPIT_API_KEY", "sp_k")
	captureCLI(t, nil)
	cliOut = fullDisk{}

	code, err := cmdExec([]string{"abc", "--", "yes"})
	if code != 125 || err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Errorf("exec: code=%d err=%v", code, err)
	}
	for name, run := range map[string]func() error{
		"create":      func() error { return cmdCreate(nil) },
		"create json": func() error { return cmdCreate([]string{"--json"}) },
		"ls":          func() error { return cmdLs(nil) },
		"ls -q":       func() error { return cmdLs([]string{"-q"}) },
		"ls --json":   func() error { return cmdLs([]string{"--json"}) },
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "no space left") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
